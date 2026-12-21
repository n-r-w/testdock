package testdock

import (
	"context"
	"fmt"
	"testing"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// mongo driver name for separating sql and mongo.
const mongoDriverName = "mongodb"

// cleanupMongoDatabase drops ordinary databases on retained servers before releasing the test client.
func (d *testDB) cleanupMongoDatabase(disconnect, drop func(context.Context) error) {
	defer func() {
		if closeErr := disconnectWithTimeout(d.closeTimeout, disconnect); closeErr != nil {
			d.t.Errorf("%v\n%s", closeErr, d.closeTimeoutDetails("mongo client", nil))
		}
	}()
	if d.shouldDropDatabase() {
		if err := d.operationState.runDatabaseOperation(func() error { return drop(context.Background()) }); err != nil {
			d.t.Logf("failed to drop database %s: %v", d.databaseName, err)
		}
	}
}

// GetMongoDatabaseV2 initializes a test MongoDB database, applies migrations, and returns a database connection.
//
//nolint:dupl // similar code, but with different drivers and options.
func GetMongoDatabaseV2(tb testing.TB, dsn string, opt ...Option) (*mongo.Database, Informer) {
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

	client, err := tDB.connectMongoDBv2(ctx)
	if err != nil {
		tb.Fatalf("cannot connect to mongo: %v", err)
	}

	tb.Cleanup(func() { tDB.cleanupMongoDatabase(client.Disconnect, tDB.dropMongoDBv2) })

	return client.Database(tDB.databaseName), tDB
}

// dropMongoDBv2 uses a fresh client because the test may have disconnected its own.
func (d *testDB) dropMongoDBv2(ctx context.Context) error {
	client, err := d.connectMongoDBv2(ctx)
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

// connectMongoDBv2 connects to MongoDB with retries.
func (d *testDB) connectMongoDBv2(ctx context.Context) (*mongo.Client, error) {
	var (
		client *mongo.Client
		err    error
	)

	url := d.url.replaceDatabase(d.databaseName)
	dsn := url.string(false)

	err = d.retryConnect(ctx, dsn, func() error {
		client, err = mongo.Connect(options.Client().ApplyURI(dsn))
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
