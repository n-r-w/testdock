package testdock

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/cenkalti/backoff/v5"
	"github.com/n-r-w/ctxlog"
)

// postgresTooManyClientsSQLState identifies PostgreSQL connection-capacity rejection.
const postgresTooManyClientsSQLState = "53300"

// postgresObjectInUseSQLState identifies a database blocked by existing sessions.
const postgresObjectInUseSQLState = "55006"

// newRetryBackoff starts promptly and increases the delay during sustained failures.
func newRetryBackoff(interval time.Duration) *backoff.ExponentialBackOff {
	const (
		initial    = 50 * time.Millisecond
		multiplier = 2
		jitter     = 0.2
	)
	return &backoff.ExponentialBackOff{
		InitialInterval:     min(initial, interval),
		RandomizationFactor: jitter,
		Multiplier:          multiplier,
		MaxInterval:         interval,
	}
}

// sqlStateError exposes a database error code without coupling retry logic to a specific driver.
type sqlStateError interface {
	SQLState() string
}

// retryPostgresOperation retries PostgreSQL capacity errors and operation-specific SQLSTATEs.
func retryPostgresOperation(
	ctx context.Context,
	logger ctxlog.ILogger,
	retryTimeout, totalRetryDuration time.Duration,
	operationName string,
	operation func() error,
	additionalStates ...string,
) error {
	retryable := func(err error) bool {
		return hasSQLState(err, postgresTooManyClientsSQLState) ||
			slices.ContainsFunc(additionalStates, func(state string) bool { return hasSQLState(err, state) })
	}
	var attempt int
	wrappedOperation := func() (struct{}, error) {
		err := operation()
		if err == nil {
			return struct{}{}, nil
		}
		if !retryable(err) {
			return struct{}{}, backoff.Permanent(err)
		}

		attempt++
		logger.Info(ctx, "retrying postgres operation", "operation", operationName, "attempt", attempt, "error", err)
		return struct{}{}, err
	}

	_, err := backoff.Retry(
		ctx,
		wrappedOperation,
		backoff.WithBackOff(newRetryBackoff(retryTimeout)),
		backoff.WithMaxElapsedTime(totalRetryDuration),
	)
	if err == nil || !retryable(err) {
		return err
	}

	return fmt.Errorf("%s retry failed after %d attempts: %w", operationName, attempt, err)
}

// hasSQLState checks wrapped driver errors through their common SQLSTATE contract.
func hasSQLState(err error, state string) bool {
	var stateErr sqlStateError
	return errors.As(err, &stateErr) && stateErr.SQLState() == state
}
