package testdock

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v5"
	"github.com/ory/dockertest/v3"
	"github.com/ory/dockertest/v3/docker"
)

//nolint:gochecknoglobals // Docker leases are shared by all tests in the process.
var (
	// dockerLifetimeMu excludes acquisitions and releases while closing all Docker resources.
	dockerLifetimeMu sync.RWMutex
	// dockerKeepAlive retains idle containers until explicit shutdown; guarded by dockerLifetimeMu.
	dockerKeepAlive bool
	// dockerResourcesMu protects concurrent lookups for different DSNs.
	dockerResourcesMu sync.Mutex
	// dockerResources indexes containers by the original DSN.
	dockerResources = make(map[string]*dockerResourceInfo)
)

// dockerResourceInfo tracks a container and its active leases for one DSN.
type dockerResourceInfo struct {
	pool        *dockertest.Pool     // client that created and owns the container
	resource    *dockertest.Resource // Docker handle used for cleanup
	port        int                  // published host port
	containerID string               // name-independent identity of the container
	count       int                  // number of live leases, guarded by per-DSN infrastructure coordination
}

// KeepDockerResources keeps Docker containers alive between tests until CloseDockerResources.
func KeepDockerResources() {
	dockerLifetimeMu.Lock()
	defer dockerLifetimeMu.Unlock()
	dockerKeepAlive = true
}

// CloseDockerResources disables retention and purges all managed Docker containers.
// Normally it should be called after all tests and their cleanups have finished.
func CloseDockerResources() {
	dockerLifetimeMu.Lock()
	defer dockerLifetimeMu.Unlock()
	dockerKeepAlive = false
	for dsn, info := range dockerResources {
		if err := info.purge(context.Background()); err != nil {
			slog.Error("failed to purge Docker resource", "error", err, "container", info.containerID)
		}
		delete(dockerResources, dsn)
	}
}

// shouldDropDatabase reports whether a database must be removed separately from its container.
func (d *testDB) shouldDropDatabase() bool {
	if d.mode != RunModeDocker {
		return true
	}

	dockerLifetimeMu.RLock()
	defer dockerLifetimeMu.RUnlock()
	return dockerKeepAlive
}

// RunMain retains Docker containers during m.Run and releases them before returning its exit code.
func RunMain(m *testing.M) int {
	KeepDockerResources()
	defer CloseDockerResources()
	return m.Run()
}

// createDockerResources takes a lease while the per-DSN infrastructure lock is held.
func (d *testDB) createDockerResources(ctx context.Context, state *databaseConcurrencyState) error {
	dockerLifetimeMu.RLock()
	defer dockerLifetimeMu.RUnlock()
	dockerResourcesMu.Lock()
	info := dockerResources[d.dsn]
	dockerResourcesMu.Unlock()
	if info == nil {
		var err error
		info, err = d.createDockerResource(ctx)
		if err != nil {
			return err
		}
		dockerResourcesMu.Lock()
		dockerResources[d.dsn] = info
		dockerResourcesMu.Unlock()
	}
	d.url.Port = info.port
	d.dockerContainerID = info.containerID
	info.count++
	d.registerDockerResourceCleanup(info, state)
	return nil
}

// unsetDockerProxyEnv removes proxy variables that can affect Docker client calls.
func (d *testDB) unsetDockerProxyEnv(ctx context.Context) {
	for _, env := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		if os.Getenv(env) != "" {
			d.logger.Info(ctx, "unset proxy env", "component", "docker", "env", env)
			_ = os.Unsetenv(env)
		}
	}
}

// createDockerResource starts a container and reads its Docker-assigned host port.
func (d *testDB) createDockerResource(ctx context.Context) (*dockerResourceInfo, error) {
	host := d.url.Host
	if host == "localhost" {
		host = "127.0.0.1"
	}
	if net.ParseIP(host) == nil {
		return nil, fmt.Errorf("docker bind host must be an IP address or localhost: %q", host)
	}
	pool, err := dockertest.NewPool(d.dockerSocketEndpoint)
	if err != nil {
		return nil, fmt.Errorf("dockertest NewPool: %w", err)
	}
	if d.unsetProxyEnv {
		d.unsetDockerProxyEnv(ctx)
	}
	if err = pool.Client.Ping(); err != nil {
		return nil, fmt.Errorf("dockertest ping: %w", err)
	}
	dockerPort := strconv.Itoa(d.dockerPort) + "/tcp"
	runOptions := &dockertest.RunOptions{ //nolint:exhaustruct // Optional SDK fields use their documented defaults.
		Repository:   d.dockerRepository,
		Tag:          d.dockerImage,
		Env:          d.dockerEnv,
		Cmd:          d.dockerCmd,
		PortBindings: map[docker.Port][]docker.PortBinding{docker.Port(dockerPort): {{HostIP: host, HostPort: ""}}},
	}
	hostConfig := func(config *docker.HostConfig) {
		config.AutoRemove = true
		config.PublishAllPorts = false
		config.RestartPolicy = docker.RestartPolicy{Name: "no", MaximumRetryCount: 0}
		if len(d.dockerTmpfs) != 0 {
			config.Tmpfs = maps.Clone(d.dockerTmpfs)
		}
	}
	resource, err := d.runDockerWithRetry(ctx, func() (*dockertest.Resource, error) {
		return pool.RunWithOptions(runOptions, hostConfig)
	})
	if err != nil {
		return nil, fmt.Errorf("dockertest RunWithOptions: %w", err)
	}
	port, err := strconv.Atoi(resource.GetPort(dockerPort))
	if err != nil {
		return nil, errors.Join(fmt.Errorf("read Docker host port: %w", err), pool.Purge(resource))
	}
	d.logger.Info(ctx, "resources created", "component", "docker", "dsn", d.dsnNoPass, "port", port)
	return &dockerResourceInfo{
		pool: pool, resource: resource, port: port, containerID: resource.Container.ID, count: 0,
	}, nil
}

// runDockerWithRetry preserves retries of transient starts without changing the host port binding.
func (d *testDB) runDockerWithRetry(
	ctx context.Context, start func() (*dockertest.Resource, error),
) (*dockertest.Resource, error) {
	const (
		maxAttempts = 10
		retryDelay  = 5 * time.Second
	)
	return backoff.Retry(ctx, start,
		backoff.WithBackOff(backoff.NewConstantBackOff(retryDelay)),
		backoff.WithMaxTries(maxAttempts), backoff.WithMaxElapsedTime(0),
		backoff.WithNotify(func(err error, delay time.Duration) {
			d.logger.Info(ctx, "RunWithOptions failed",
				"component", "docker", "dsn", d.dsnNoPass, "retry_delay", delay, "error", err)
		}),
	)
}

// registerDockerResourceCleanup releases the lease after database and connection cleanup.
func (d *testDB) registerDockerResourceCleanup(info *dockerResourceInfo, state *databaseConcurrencyState) {
	d.t.Cleanup(func() {
		if err := state.initializeInfrastructure(func() error { return d.releaseDockerResource(info) }); err != nil {
			d.logger.Info(context.Background(), "failed to purge Docker resource", "error", err)
		}
	})
}

// releaseDockerResource purges the container when the final lease ends and retention is disabled.
func (d *testDB) releaseDockerResource(info *dockerResourceInfo) error {
	dockerLifetimeMu.RLock()
	defer dockerLifetimeMu.RUnlock()
	dockerResourcesMu.Lock()
	if dockerResources[d.dsn] != info {
		dockerResourcesMu.Unlock()
		return nil
	}
	info.count--
	purge := info.count == 0 && !dockerKeepAlive
	if purge {
		delete(dockerResources, d.dsn)
	}
	dockerResourcesMu.Unlock()
	if purge {
		return info.purge(context.Background())
	}
	return nil
}

// purge retries removal through short Docker daemon failures.
func (info *dockerResourceInfo) purge(ctx context.Context) error {
	const maxTime = 10 * time.Second
	_, err := backoff.Retry(ctx, func() (struct{}, error) {
		purgeErr := info.pool.Purge(info.resource)
		var missing *docker.NoSuchContainer
		if errors.As(purgeErr, &missing) {
			purgeErr = nil
		}
		return struct{}{}, purgeErr
	}, backoff.WithBackOff(backoff.NewConstantBackOff(time.Second)), backoff.WithMaxElapsedTime(maxTime))
	return err
}
