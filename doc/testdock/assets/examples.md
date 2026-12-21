<examples>
<example name="per-test-pgx-with-migrations">
```go
func TestRepository(t *testing.T) {
    t.Parallel()

    pool, _ := testdock.GetPgxPool(
        t,
        testdock.DefaultPostgresDSN,
        testdock.WithMigrations("{migrations directory}", testdock.GooseMigrateFactoryPGX),
    )

    // {Prepare isolated test data through pool.}
    // {Run code under test with pool.}
    // {Assert results through pool.}
}
```
</example>

<example name="postgres-template-parallel-subtests">
```go
func TestRepositoryGroup(t *testing.T) {
    template := testdock.NewPostgresTemplate(
        t,
        testdock.DefaultPostgresDSN,
        testdock.WithPostgresTemplateOptions(
            testdock.WithMigrations("{migrations directory}", testdock.GooseMigrateFactoryPGX),
        ),
    )

    for _, name := range []string{"first", "second"} {
        t.Run(name, func(t *testing.T) {
            t.Parallel()

            pool, _ := template.GetPgxPool(t)
            // {Run the test with an isolated clone through pool.}
        })
    }
}
```
</example>
</examples>
