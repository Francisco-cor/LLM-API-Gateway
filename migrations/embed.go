// Package migrations embeds the SQL migrations so the released binary can
// apply them without shipping loose files. One directory, checksummed versions.
package migrations

import "embed"

// Files holds every .sql migration in version order.
//
//go:embed *.sql
var Files embed.FS
