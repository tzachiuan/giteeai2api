package config

import (
	"reflect"
	"testing"
	"time"
)

func TestModelCatalogCapabilityAndOrdering(t *testing.T) {
	c := &Config{DefaultModel: "z-image-turbo", EditModel: "Qwen-Image-Edit-2511", AsyncEditModels: []string{"Qwen-Image-Edit-2511"}, EditModels: []string{"legacy-no-adapter"}, UpscaleModels: []string{"Real-ESRGAN"}, UpscaleMaxSide: 4096, MaxSide: 2048, ModelMap: map[string]string{"restore": "org/real-esrgan", "edit": "Qwen-Image-Edit-2511", "gen": "z-image-turbo", "chain": "restore"}}
	for _, tc := range []struct {
		id, cap string
		ok      bool
	}{{"gen", "generation", true}, {"restore", "upscaling", true}, {"restore", "generation", false}, {"edit", "edits", true}, {"edit", "generation", false}, {"legacy-no-adapter", "edits", false}, {"chain", "upscaling", false}} {
		if got := c.ModelInfoFor(tc.id).Supports(tc.cap); got != tc.ok {
			t.Errorf("%s %s=%v", tc.id, tc.cap, got)
		}
	}
	seen := map[string]bool{}
	previous := ""
	for _, m := range c.ModelCatalog() {
		if seen[m.ID] || m.ID < previous {
			t.Fatalf("not unique sorted catalog: %v", c.ModelCatalog())
		}
		seen[m.ID] = true
		previous = m.ID
	}
	if !reflect.DeepEqual(c.ModelInfoFor("restore").Capabilities, []string{"edits", "upscaling"}) {
		t.Fatal("wrong upscale capabilities")
	}
	c.UpscaleModels = nil
	if c.ModelInfoFor("restore").Enabled {
		t.Fatal("disabled alias advertised")
	}
}

func TestValidateRejectsUnsafeConfiguration(t *testing.T) {
	valid := func() *Config {
		return &Config{UpstreamBase: "https://up.example/v1", PublicBaseURL: "https://public.example", TokenConcurrency: 2, MaxRetries: 3, QueueTimeout: time.Second, UpstreamTimeout: time.Second, AsyncTaskTimeout: time.Second, AsyncPollInterval: time.Second, MaxSide: 2048, ImageTTL: time.Hour, LogRetentionDays: 30}
	}
	if err := valid().Validate(); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*Config){func(c *Config) { c.UpstreamBase = ":bad" }, func(c *Config) { c.UpstreamBase = "https://user:pass@up.example/v1" }, func(c *Config) { c.PublicBaseURL = "javascript:bad" }, func(c *Config) { c.MaxRetries = -1 }, func(c *Config) { c.MaxRetries = 11 }, func(c *Config) { c.TokenConcurrency = 0 }, func(c *Config) { c.QueueTimeout = 0 }, func(c *Config) { c.MaxSide = 100000 }, func(c *Config) { c.ImageTTL = 0 }, func(c *Config) { c.LogRetentionDays = 0 }} {
		c := valid()
		change(c)
		if c.Validate() == nil {
			t.Errorf("accepted invalid configuration: %+v", c)
		}
	}
}
