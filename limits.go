// Package caddy_limits links the limits handler into a Caddy build. This
// file is the only Go file at the module root; every plugin package is
// blank-imported so its init registrations run.
package caddy_limits

import (
	_ "github.com/frinknet/caddy-limits/pkg/limits"
)
