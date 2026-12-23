package migratekit

// NewWithDriver opens a migrator on a given database driver, for tests of Up
// without PostgreSQL.
var NewWithDriver = newMigrator
