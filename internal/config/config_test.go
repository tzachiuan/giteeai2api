package config

import (
	"reflect"
	"testing"
)

func TestUpscaleModelNames(t *testing.T) {
	for _, model := range []string{"Real-ESRGAN", "real-esrgan", "REAL-ESRGAN", "vendor/Real-ESRGAN", "org/team/rEaL-eSrGaN", "  Real-ESRGAN  "} {
		if !IsUpscaleName(model) {
			t.Errorf("IsUpscaleName(%q) = false", model)
		}
	}
	for _, model := range []string{"", "vendor/", "Real-ESRGAN-x4", "not-Real-ESRGAN", "Real-ESRGAN/other", "Qwen-Image-Edit-2511"} {
		if IsUpscaleName(model) {
			t.Errorf("IsUpscaleName(%q) = true", model)
		}
	}
}

func TestUpscaleResolveModelAndEnablement(t *testing.T) {
	cfg := &Config{
		UpscaleModels: []string{"vendor/REAL-ESRGAN"},
		ModelMap:      map[string]string{"restore": "vendor/Real-ESRGAN", "second-hop": "restore", "edit": "Qwen-Image-Edit-2511"},
	}
	for _, tc := range []struct {
		model, resolved string
		upscale         bool
	}{
		{"restore", "vendor/Real-ESRGAN", true},
		{"Real-ESRGAN", "Real-ESRGAN", true},
		{"vendor/real-esrgan", "vendor/real-esrgan", true},
		{"RESTORE", "RESTORE", false},
		{"second-hop", "restore", false},
		{"edit", "Qwen-Image-Edit-2511", false},
		{"z-image-turbo", "z-image-turbo", false},
	} {
		t.Run(tc.model, func(t *testing.T) {
			if got := cfg.ResolveModel(tc.model); got != tc.resolved {
				t.Errorf("ResolveModel = %q, want %q", got, tc.resolved)
			}
			if got := cfg.IsUpscaleModel(tc.model); got != tc.upscale {
				t.Errorf("IsUpscaleModel = %v, want %v", got, tc.upscale)
			}
			if tc.upscale && !cfg.IsEditModel(tc.model) {
				t.Error("upscale models must never be classified as text-to-image")
			}
		})
	}
	for _, enabled := range [][]string{nil, {}, {"Qwen-Image-Edit-2511"}} {
		cfg.UpscaleModels = enabled
		if cfg.IsUpscaleModel("Real-ESRGAN") || cfg.IsUpscaleModel("restore") {
			t.Errorf("upscaling enabled with model list %v", enabled)
		}
		if !cfg.IsEditModel("restore") {
			t.Error("disabled upscaler still has no generation capability")
		}
	}
}

func TestUpscaleRoutingPreservesEditAliasCapabilities(t *testing.T) {
	cfg := &Config{AsyncEditModels: []string{"Qwen-Image-Edit-2511"}, ModelMap: map[string]string{"edit-alias": "Qwen-Image-Edit-2511"}}
	if !cfg.IsEditModel("edit-alias") || cfg.IsUpscaleModel("edit-alias") {
		t.Error("async edit alias must retain edit-only capabilities")
	}
}

func TestUpscaleOutputSideHardLimit(t *testing.T) {
	for _, tc := range []struct{ configured, want int }{
		{-1, 4096}, {0, 4096}, {1, 4}, {3, 4}, {4, 4},
		{1024, 1024}, {4095, 4095}, {4096, 4096}, {4097, 4096}, {1 << 30, 4096},
	} {
		cfg := &Config{UpscaleMaxSide: tc.configured}
		if got := cfg.UpscaleOutputSide(); got != tc.want {
			t.Errorf("UpscaleOutputSide(%d) = %d, want %d", tc.configured, got, tc.want)
		}
	}
}

func TestUpscaleConfigLoad(t *testing.T) {
	// Never read a deployment .env while checking environment defaults.
	t.Chdir(t.TempDir())
	t.Setenv("UPSCALE_MODELS", "")
	t.Setenv("UPSCALE_MAX_SIDE", "")
	if cfg := Load(); !reflect.DeepEqual(cfg.UpscaleModels, []string{"Real-ESRGAN"}) || cfg.UpscaleMaxSide != 4096 {
		t.Fatalf("upscale defaults = %v, %d", cfg.UpscaleModels, cfg.UpscaleMaxSide)
	}
	t.Setenv("UPSCALE_MODELS", "vendor/Real-ESRGAN; Real-ESRGAN\nreal-esrgan")
	for _, tc := range []struct {
		value string
		want  int
	}{{"8192", 4096}, {"4096", 4096}, {"2048", 2048}, {"0", 4}, {"-5", 4}, {"invalid", 4096}} {
		t.Setenv("UPSCALE_MAX_SIDE", tc.value)
		cfg := Load()
		if cfg.UpscaleMaxSide != tc.want || cfg.UpscaleOutputSide() != tc.want {
			t.Errorf("UPSCALE_MAX_SIDE=%q gives %d/%d, want %d", tc.value, cfg.UpscaleMaxSide, cfg.UpscaleOutputSide(), tc.want)
		}
		if !reflect.DeepEqual(cfg.UpscaleModels, []string{"vendor/Real-ESRGAN", "Real-ESRGAN", "real-esrgan"}) {
			t.Errorf("parsed models = %v", cfg.UpscaleModels)
		}
	}
}
