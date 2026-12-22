package appapi

import (
	"cmp"
	"encoding/json"
	"io/fs"
	"net/http"
	"strings"

	"github.com/reasonr-lang/reasonr-engine/port"
)

// The web app manifest per app (compiler plan 0053, U4): an app installs
// as its own — its title, its start and scope /ui/{App}/, the brand's
// colours and logo — before anyone signs in, so it is the default
// tenant's (or ?tenant=), in the language the browser asks for.

// webManifest is GET /ui/{App}/manifest.webmanifest; false — not an app's.
func (s *Server) webManifest(w http.ResponseWriter, r *http.Request, app string) bool {
	tenant := cmp.Or(port.Tenant(r.URL.Query().Get("tenant")), port.DefaultTenant)
	sc, err := s.x.Schema(tenant)
	if err != nil || s.opts.Catalog == nil {
		return false
	}
	model := s.opts.Catalog.UI(sc)
	if model == nil || model.UI().App(app) == nil {
		return false
	}
	a := model.UI().App(app)
	m := model.Manifest(app, lang(r, model.UI(), a), "web")
	scope := "/ui/" + app + "/"
	icon := map[string]string{"src": "/ui/icon.svg", "sizes": "any", "type": "image/svg+xml", "purpose": "any maskable"}
	theme, background := "#2f6fed", "#ffffff"
	if th := s.theme(tenant, app); th != nil {
		theme = cmp.Or(th.Tokens["primary"], theme)
		background = cmp.Or(th.Tokens["background"], background)
		if th.Logo != "" {
			icon = map[string]string{"src": th.Logo, "sizes": "any", "purpose": "any"}
		}
	}
	body := map[string]any{
		"id": scope, "name": m.Title, "short_name": m.Title, "lang": m.Lang, "start_url": scope, "scope": scope,
		"display": "standalone", "theme_color": theme, "background_color": background, "icons": []any{icon},
	}
	data, _ := json.Marshal(body)
	w.Header().Set("Content-Type", "application/manifest+json")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(data)
	return true
}

// appIndex is the runtime's page under /ui/{App}/: its manifest link names
// the app's own manifest.
func appIndex(fsys fs.FS, app string) ([]byte, bool) {
	data, err := fs.ReadFile(fsys, "index.html")
	if err != nil || !strings.Contains(string(data), `href="/ui/manifest.webmanifest"`) {
		return nil, false
	}
	return []byte(strings.Replace(string(data), `href="/ui/manifest.webmanifest"`, `href="/ui/`+app+`/manifest.webmanifest"`, 1)), true
}
