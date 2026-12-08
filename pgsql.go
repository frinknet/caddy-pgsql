package caddypgsql

import (
	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
	"github.com/frinknet/caddy-pgsql/pkg/plugin"
)

func init() {
	caddy.RegisterModule(plugin.Engine{})
	caddy.RegisterModule(new(plugin.PGSQL))

	httpcaddyfile.RegisterGlobalOption("pgsql", plugin.ParseGlobalOption)
	httpcaddyfile.RegisterHandlerDirective("pgsql", plugin.ParseHandler)
	httpcaddyfile.RegisterDirectiveOrder("pgsql", "before", "respond")
}

var (
	_ caddy.Module = plugin.Engine{}
	_ caddy.Module = (*plugin.PGSQL)(nil)
)
