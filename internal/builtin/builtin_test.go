package builtin

import (
	"context"
	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/appapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/telemetry"
	"github.com/reasonr-lang/reasonr-engine/internal/config"
	"github.com/reasonr-lang/reasonr-engine/internal/registry"
)

func TestLocalKMS(t *testing.T) {
	key := "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="
	file := filepath.Join(t.TempDir(), "master.key")
	if err := os.WriteFile(file, []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REASONR_TEST_MASTER", key)
	f, err := registry.KMS("local")
	if err != nil {
		t.Fatal(err)
	}
	d := registry.Deps{Logger: telemetry.Discard(), Test: true}
	var wrapped []byte
	for _, src := range []string{"{ type: local, key: " + key + " }", "{ type: local, key_env: REASONR_TEST_MASTER }", "{ type: local, key_file: " + file + " }"} {
		n, err := config.Parse([]byte(src))
		if err != nil {
			t.Fatal(err)
		}
		k, err := f(n, d)
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		if wrapped == nil {
			wrapped, _ = k.Wrap(context.Background(), "t", []byte("k"))
		}
		if p, err := k.Unwrap(context.Background(), "t", wrapped); err != nil || string(p) != "k" {
			t.Fatalf("%s: different keys: %v", src, err)
		}
	}
	for src, want := range map[string]string{
		"{ type: local }":             "set key",
		"{ type: local, key: abc }":   "must be 32 bytes",
		"{ type: local, key: \"!\" }": "base64",
		"{ type: local, keys: abc }":  "unknown key",
	} {
		n, _ := config.Parse([]byte(src))
		if _, err := f(n, d); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v; want %q", src, err, want)
		}
	}
}

// TestUIMap: ui.map takes raster tiles or a MapLibre style with its dark
// one; it needs one of them.
func TestUIMap(t *testing.T) {
	read := func(yaml string) (*reasonr.MapTiles, error) {
		t.Helper()
		cfg, err := config.Decode([]byte("ingress:\n  - type: http\n    ui:\n      " + yaml + "\n"))
		if err != nil {
			t.Fatal(err)
		}
		opts, err := uiOptions(cfg.Ingress[0].Get("ui"), registry.Deps{})
		return opts.Map, err
	}
	m, err := read("map: { style: /ui/map/fareline-light.json, style_dark: /ui/map/fareline-dark.json }")
	if err != nil || m == nil || m.Style != "/ui/map/fareline-light.json" || m.StyleDark != "/ui/map/fareline-dark.json" || m.Tiles != "" {
		t.Fatalf("a style: %+v %v", m, err)
	}
	if m, err := read("map: { tiles: \"https://tiles.example/{z}/{x}/{y}.png\" }"); err != nil || m.Tiles == "" {
		t.Fatalf("tiles: %+v %v", m, err)
	}
	if _, err := read("map: { attribution: x }"); err == nil || !strings.Contains(err.Error(), "tiles") {
		t.Fatalf("neither tiles nor a style: %v", err)
	}
}

// TestUIThemes: ui.themes are brands with WCAG AA's contrast, ui.theme and
// tenants.<t>.theme choose among them (compiler plan 0053, U3).
func TestUIThemes(t *testing.T) {
	read := func(yaml string) (appapi.Options, error) {
		t.Helper()
		cfg, err := config.Decode([]byte(yaml))
		if err != nil {
			t.Fatal(err)
		}
		return uiOptions(cfg.Ingress[0].Get("ui"), registry.Deps{TenantThemes: cfg.TenantThemes})
	}
	const head = "tenants:\n  default: {}\n  lonestar: { theme: { default: lonestar, Driver: night } }\ningress:\n  - type: http\n    ui:\n      theme: fareline\n      themes:\n"
	opts, err := read(head + `        fareline: { primary: "#2f6fed", radius: 8 }
        lonestar: { primary: "#b3261e", font: Georgia, logo: /brand/lonestar.svg, map_style: /brand/lonestar.json }
        night: { background: "#101418", surface: "#1b2128", text: "#e6e9ee", dark: { primary: "#3b6fd8" } }
`)
	if err != nil {
		t.Fatal(err)
	}
	if opts.Theme[""] != "fareline" || opts.TenantThemes["lonestar"]["Driver"] != "night" || opts.TenantThemes["lonestar"][""] != "lonestar" ||
		opts.Themes["lonestar"].Logo != "/brand/lonestar.svg" || opts.Themes["lonestar"].Tokens["font"] != "Georgia" || opts.Themes["night"].Dark["primary"] != "#3b6fd8" {
		t.Errorf("themes: %+v %+v", opts.Theme, opts.TenantThemes)
	}
	if _, err := read(head + `        fareline: { primary: "#ffd54f" }
        lonestar: { primary: "#b3261e" }
        night: { primary: "#b3261e" }
`); err == nil || !strings.Contains(err.Error(), "white on primary is") {
		t.Errorf("a pale primary: %v", err)
	}
	if _, err := read(head + `        fareline: { primary: "#2f6fed" }
`); err == nil || !strings.Contains(err.Error(), "not in ui.themes") {
		t.Errorf("a tenant's unknown theme: %v", err)
	}
}
