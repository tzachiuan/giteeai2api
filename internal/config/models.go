package config

import (
	"sort"
	"strings"
)

type ModelInfo struct {
	ID            string   `json:"id"`
	UpstreamModel string   `json:"upstream_model"`
	Capabilities  []string `json:"capabilities"`
	Enabled       bool     `json:"enabled"`
	MaxOutputSide int      `json:"max_output_side"`
}

// ModelInfoFor resolves an alias once. All routes and directory responses use
// these capability rules rather than interpreting model names independently.
func (c *Config) ModelInfoFor(id string) ModelInfo {
	id = strings.TrimSpace(id)
	target := c.ResolveModel(id)
	info := ModelInfo{ID: id, UpstreamModel: target, Enabled: id != "", MaxOutputSide: c.MaxSide}
	switch {
	case IsUpscaleName(target):
		info.Capabilities = []string{"edits", "upscaling"}
		info.Enabled = c.IsUpscaleModel(id)
		info.MaxOutputSide = c.UpscaleOutputSide()
	case c.IsAsyncEditModel(target):
		info.Capabilities = []string{"edits"}
	case contains(c.EditModels, target):
		// Legacy sync edit declarations have no execution adapter. Do not advertise
		// an enabled endpoint that will invariably reject them.
		info.Capabilities = []string{"edits"}
		info.Enabled = false
	default:
		info.Capabilities = []string{"generation"}
	}
	return info
}

func (m ModelInfo) Supports(capability string) bool {
	if !m.Enabled {
		return false
	}
	for _, v := range m.Capabilities {
		if v == capability {
			return true
		}
	}
	return false
}

func (c *Config) ModelCatalog() []ModelInfo {
	ids := map[string]bool{}
	for _, id := range []string{c.DefaultModel, c.EditModel} {
		if id != "" {
			ids[id] = true
		}
	}
	for id := range c.ModelMap {
		ids[id] = true
	}
	for _, list := range [][]string{c.AsyncEditModels, c.EditModels, c.UpscaleModels} {
		for _, id := range list {
			if id != "" {
				ids[id] = true
			}
		}
	}
	names := make([]string, 0, len(ids))
	for id := range ids {
		names = append(names, id)
	}
	sort.Strings(names)
	items := make([]ModelInfo, 0, len(names))
	for _, id := range names {
		items = append(items, c.ModelInfoFor(id))
	}
	return items
}
