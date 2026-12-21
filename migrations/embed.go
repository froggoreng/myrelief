package migrations

import "embed"

//go:embed 001_init.sql 002_seed.sql 003_myrelief_platform.sql
var FS embed.FS
