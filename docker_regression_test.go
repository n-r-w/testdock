package testdock

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ory/dockertest/v3"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// TestPostgresDockerImageCommands checks default tuning and that image defaults can still be selected.
func TestPostgresDockerImageCommands(t *testing.T) {
	t.Parallel()
	const customRepo = "bitnamilegacy/postgresql"
	// Arrange: Prepare each configuration with the normal Postgres option path.
	for _, tt := range []struct {
		name    string
		options []Option
		tuned   bool
	}{
		{name: "official", options: nil, tuned: true},
		{name: "explicit image default", options: []Option{WithDockerCmd(nil)}, tuned: false},
		{name: "custom repository", options: []Option{WithDockerRepository(customRepo)}, tuned: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			db := newDatabaseConfig(t, pgxDriverName, DefaultPostgresDSN)
			options := getPostgresOptions(t, DefaultPostgresDSN, append([]Option{WithMode(RunModeDocker)}, tt.options...)...)

			// Act.
			require.NoError(t, db.prepareOptions(pgxDriverName, options))

			// Assert.
			if tt.tuned {
				require.Contains(t, db.dockerCmd, "fsync=off")
			} else {
				require.Nil(t, db.dockerCmd)
			}
		})
	}
}

// TestPostgresDockerRunsImageDefault verifies explicit nil and an installed custom image keep their own startup commands.
func TestPostgresDockerRunsImageDefault(t *testing.T) {
	// Arrange: Run serially so the two option sets never share a container.
	t.Run("official explicit nil", func(t *testing.T) {
		pool, _ := GetPgxPool(t, DefaultPostgresDSN, WithMode(RunModeDocker),
			WithDockerImage(testPostgresImage), WithDockerCmd(nil))

		// Act and assert: The image keeps its durability defaults.
		var fsync string
		require.NoError(t, pool.QueryRow(t.Context(), "SHOW fsync").Scan(&fsync))
		require.Equal(t, "on", fsync)
	})
	t.Run("custom image", func(t *testing.T) {
		const (
			repo = "bitnamilegacy/postgresql"
			tag  = "16.1.0-debian-11-r15"
		)
		dockerPool, err := dockertest.NewPool("")
		require.NoError(t, err)
		image, err := dockerPool.Client.InspectImage(repo + ":" + tag)
		if err != nil {
			t.Skipf("optional custom image not available locally: %v", err)
		}

		// Act.
		_, info := GetPgxPool(t, DefaultPostgresDSN, WithMode(RunModeDocker),
			WithDockerRepository(repo), WithDockerImage(tag),
			WithDockerEnv([]string{"POSTGRESQL_PASSWORD=secret"}))

		// Assert: Docker ran the image's CMD, not TestDock's official-image command.
		container, err := dockerPool.Client.InspectContainer(info.(*testDB).dockerContainerID)
		require.NoError(t, err)
		require.Equal(t, image.Config.Cmd, container.Config.Cmd)
	})
}

// TestRetainedDockerMongoDropsOrdinaryDatabases verifies both drivers drop databases without purging the server.
func TestRetainedDockerMongoDropsOrdinaryDatabases(t *testing.T) {
	// Arrange.
	KeepDockerResources()
	t.Cleanup(CloseDockerResources)
	options := []Option{WithDockerImage("6.0.20"), WithMode(RunModeDocker)}
	var first, second, containerID string

	// Act: Write real data so MongoDB creates each temporary database.
	t.Run("v1", func(t *testing.T) {
		db, info := GetMongoDatabase(t, DefaultMongoDSN, options...)
		_, err := db.Collection("retention").InsertOne(t.Context(), bson.M{"value": 1})
		require.NoError(t, err)
		first = info.DatabaseName()
		containerID = info.(*testDB).dockerContainerID
	})
	t.Run("v2", func(t *testing.T) {
		db, info := GetMongoDatabaseV2(t, DefaultMongoDSN, options...)
		_, err := db.Collection("retention").InsertOne(t.Context(), bson.M{"value": 2})
		require.NoError(t, err)
		second = info.DatabaseName()
	})

	// Assert.
	db, info := GetMongoDatabaseV2(t, DefaultMongoDSN, options...)
	require.Equal(t, containerID, info.(*testDB).dockerContainerID)
	names, err := db.Client().ListDatabaseNames(t.Context(), bson.D{})
	require.NoError(t, err)
	require.NotContains(t, names, first)
	require.NotContains(t, names, second)
}

// TestDockerRunRetriesTransientErrors verifies the original retry delay and successful retry.
func TestDockerRunRetriesTransientErrors(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// Arrange.
		db := newDatabaseConfig(t, pgxDriverName, DefaultPostgresDSN)
		transient := errors.New("temporary daemon error")
		resource := &dockertest.Resource{}
		attempts := 0
		started := time.Now()

		// Act.
		got, err := db.runDockerWithRetry(t.Context(), func() (*dockertest.Resource, error) {
			attempts++
			if attempts == 1 {
				return nil, transient
			}
			return resource, nil
		})

		// Assert.
		require.NoError(t, err)
		require.Same(t, resource, got)
		require.Equal(t, 2, attempts)
		require.Equal(t, 5*time.Second, time.Since(started))
	})
}
