// Package migrations embeds the SQLite schema migrations applied by
// internal/store. Kept at the repo root, alongside cmd/, internal/, and
// config/, because a migration is a deployable unit in its own right, not an
// implementation detail of the store package.
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS
