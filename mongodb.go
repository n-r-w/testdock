package testdock

import (
	"context"
	"fmt"
	"testing"

	mongov1 "go.mongodb.org/mongo-driver/mongo"
	optionsv1 "go.mongodb.org/mongo-driver/mongo/options"
)

// GetMongoDatabase initializes a test MongoDB database, applies migrations, and returns a database connection.
//
//nolint:dupl // similar code, but with different drivers and options.
func GetMongoDatabase(tb testing.TB, dsn string, opt ...Option) (*mongov1.Database, Informer) {
	tb.Helper()

	ctx := context.Background()

	url, err := parseURL(dsn)
	if err != nil {
		tb.Fatalf("failed to parse dsn: %v", err)
	}

	optPrepared := make([]Option, 0, len(opt))
	optPrepared = append(optPrepared,
		WithDockerRepository("mongo"),
		WithDockerImage("latest"),
	)
	if url.User != "" {
		optPrepared = append(optPrepared,
			WithDockerEnv([]string{
				fmt.Sprintf("MONGO_INITDB_ROOT_USERNAME=%s", url.User),
				fmt.Sprintf("MONGO_INITDB_ROOT_PASSWORD=%s", url.Password),
			}))
	}

	optPrepared = append(optPrepared, opt...)

	tDB := newTDB(ctx, tb, mongoDriverName, dsn, optPrepared)

	client, err := tDB.connectMongoDB(ctx)
	if err != nil {
		tb.Fatalf("cannot connect to mongo: %v", err)
	}

	tb.Cleanup(func() { tDB.cleanupMongoDatabase(client.Disconnect, tDB.dropMongoDB) })

	return client.Database(tDB.databaseName), tDB
}

// dropMongoDB uses a fresh client because the test may have disconnected its own.
func (d *testDB) dropMongoDB(ctx context.Context) error {
	client, err := d.connectMongoDB(ctx)
	if err != nil {
		return fmt.Errorf("connect to mongo for cleanup: %w", err)
	}
	defer func() {
		if disconnectErr := client.Disconnect(ctx); disconnectErr != nil {
			d.t.Logf("cannot disconnect mongo cleanup client: %v", disconnectErr)
		}
	}()
	return client.Database(d.databaseName).Drop(ctx)
}

// connectMongoDB connects to MongoDB with retries.
func (d *testDB) connectMongoDB(ctx context.Context) (*mongov1.Client, error) {
	var (
		client *mongov1.Client
		err    error
	)

	url := d.url.replaceDatabase(d.databaseName)
	dsn := url.string(false)

	err = d.retryConnect(ctx, dsn, func() error {
		client, err = mongov1.Connect(ctx, optionsv1.Client().ApplyURI(dsn))
		if err != nil {
			return fmt.Errorf("mongo connect: %w", err)
		}

		if err = client.Ping(ctx, nil); err != nil {
			return fmt.Errorf("mongo ping: %w", err)
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("connect mongo url (%s): %w", url.string(true), err)
	}

	return client, nil
}
