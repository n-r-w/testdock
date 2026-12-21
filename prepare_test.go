package testdock

import (
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDatabaseConcurrencyStateResizes verifies growth admits work and shrinkage drains it first.
func TestDatabaseConcurrencyStateResizes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// Arrange.
		state := newDatabaseConcurrencyState()
		state.setLimit(1)
		var workers sync.WaitGroup
		started := make(chan struct{}, 3)
		release := make(chan struct{})
		for range cap(started) {
			workers.Go(func() {
				_ = state.runDatabaseOperation(func() error {
					started <- struct{}{}
					<-release
					return nil
				})
			})
		}
		synctest.Wait()
		initialAdmissions := len(started)

		// Act: Admit one more worker, then shrink below the active count.
		state.setLimit(2)
		synctest.Wait()
		afterGrowth := len(started)
		state.setLimit(1)
		release <- struct{}{}
		synctest.Wait()
		afterOneRelease := len(started)
		release <- struct{}{}
		synctest.Wait()
		afterDrain := len(started)
		close(release)
		workers.Wait()

		// Assert.
		assert.Equal(t, 1, initialAdmissions)
		assert.Equal(t, 2, afterGrowth)
		assert.Equal(t, 2, afterOneRelease)
		assert.Equal(t, 3, afterDrain)
	})
}

// TestDatabaseConcurrencyStateLimitsOperations verifies that preparation and cleanup for one DSN
// share a single capacity limit.
func TestDatabaseConcurrencyStateLimitsOperations(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		// ARRANGE: Start one more request than the configured database operation limit.
		const requestCount = maxParallelDatabaseOperations + 1

		state := newDatabaseConcurrencyState()
		started := make(chan struct{}, requestCount)
		release := make(chan struct{})
		errors := make(chan error, requestCount)
		var workers sync.WaitGroup

		// ACT: Keep every admitted database operation active until the shared limit is observed.
		for range requestCount {
			workers.Go(func() {
				errors <- state.runDatabaseOperation(func() error {
					started <- struct{}{}
					<-release
					return nil
				})
			})
		}

		for range maxParallelDatabaseOperations {
			<-started
		}
		synctest.Wait()

		// ASSERT: The extra request must remain blocked until an active preparation finishes.
		startedBeyondLimit := false
		select {
		case <-started:
			startedBeyondLimit = true
		default:
		}

		close(release)
		workers.Wait()
		close(errors)

		assert.False(t, startedBeyondLimit)
		for err := range errors {
			require.NoError(t, err)
		}
	})
}

func checkInformer(t *testing.T, defaultDSN string, informer Informer) {
	t.Helper()

	defaultURL, err := parseURL(defaultDSN)
	require.NoError(t, err)

	url, err := parseURL(informer.DSN())
	require.NoError(t, err)

	require.NotEqual(t, defaultURL.Database, url.Database)
	require.NotEqual(t, defaultURL.Database, informer.DatabaseName())
}
