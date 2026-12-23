// Package main implements the com.paca.azuredevops backend WASM plugin: the
// Azure DevOps Repos provider of Paca's Git provider SPI (spi_*.go). Core
// drives it through the internal-only POST /_git/:op routes; the plugin has no
// routes of its own and no frontend. Connections are personal access tokens,
// each bound to one Azure DevOps organization, kept encrypted here.
package main

import (
	plugin "github.com/Paca-AI/plugin-sdk-go"
	"github.com/Paca-AI/plugin-sdk-go/gitprovider/serve"
)

// adoPlugin implements plugin.Plugin.
type adoPlugin struct {
	db  *plugin.DB
	log *plugin.Logger
	cfg *plugin.Config
}

// Init mounts the provider operations.
func (p *adoPlugin) Init(ctx *plugin.Context) error {
	p.db = ctx.DB()
	p.log = ctx.Log()
	p.cfg = ctx.Config()
	serve.Register(ctx, newProvider(newDBStore(p)))
	return nil
}

// Shutdown is a no-op for this plugin.
func (p *adoPlugin) Shutdown() {}
