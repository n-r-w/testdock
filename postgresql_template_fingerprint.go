package testdock

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash"
	"io/fs"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
)

// templateNameDigestLength is the number of hex digits in a shared template name.
const templateNameDigestLength = 16

// templateMigration captures the exact content and numeric version of one migration file.
type templateMigration struct {
	path      string // slash-separated path relative to the migrations directory
	version   int64  // numeric prefix, including version zero
	versioned bool   // whether the filename has a valid numeric prefix
	content   []byte // original, unnormalized bytes
}

// readTemplateMigrations snapshots files in deterministic relative-path order.
func (d *testDB) readTemplateMigrations() ([]templateMigration, error) {
	if d.migrationsDir == "" {
		return nil, nil
	}
	source := os.DirFS(d.migrationsDir)
	var files []templateMigration
	err := fs.WalkDir(source, ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !entry.Type().IsRegular() && entry.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		version, ok := migrationFileVersion(name)
		file := templateMigration{path: name, version: version, versioned: ok, content: nil}
		if !file.includedThrough(d.migrationTargetVersion) {
			return nil
		}
		content, readErr := fs.ReadFile(source, name)
		if readErr != nil {
			return readErr
		}
		file.content = content
		files = append(files, file)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read migrations for postgres template: %w", err)
	}
	slices.SortFunc(files, func(a, b templateMigration) int { return cmp.Compare(a.path, b.path) })
	return files, nil
}

// includedThrough includes unversioned inputs conservatively and skips only known future migrations.
func (m templateMigration) includedThrough(target int64) bool {
	return target == 0 || !m.versioned || m.version <= target
}

// migrationFileVersion parses non-negative numeric prefixes used by Goose and golang-migrate.
func migrationFileVersion(name string) (int64, bool) {
	prefix, _, ok := strings.Cut(path.Base(name), "_")
	if !ok || strings.Trim(prefix, "0123456789") != "" {
		return 0, false
	}
	version, err := strconv.ParseInt(prefix, 10, 64)
	return version, err == nil
}

// templateDigest identifies a reproducible snapshot of PostgreSQL preparation inputs.
type templateDigest [sha256.Size]byte

// short returns a lowercase hexadecimal identifier fragment.
func (d templateDigest) short(length int) string { return hex.EncodeToString(d[:])[:length] }

// lockKey maps the leading eight digest bytes into PostgreSQL's signed bigint key space.
func (d templateDigest) lockKey() int64 {
	return int64(binary.BigEndian.Uint64(d[:8])) //nolint:gosec // Preserve the digest bits in the signed key space.
}

// templateFingerprint includes exact file contents, configuration identity and the requested migration boundary.
func (d *testDB) templateFingerprint(
	key string, files []templateMigration, version int64, encodeTarget bool,
) templateDigest {
	h := sha256.New()
	writeFingerprintField(h, []byte(d.driver))
	writeFingerprintField(h, []byte(d.connectDatabase))
	writeFingerprintField(h, []byte(key))
	if encodeTarget && version > 0 {
		writeFingerprintField(h, []byte(strconv.FormatInt(version, 10)))
	} else {
		writeFingerprintField(h, nil)
	}
	for _, file := range files {
		if !file.includedThrough(version) {
			continue
		}
		writeFingerprintField(h, []byte(file.path))
		writeFingerprintField(h, file.content)
	}
	return templateDigest(h.Sum(nil))
}

// writeFingerprintField frames variable-length fields so adjacent fields cannot alias.
func writeFingerprintField(h hash.Hash, data []byte) {
	var length [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(length[:], uint64(len(data)))
	_, _ = h.Write(length[:n])
	_, _ = h.Write(data)
}
