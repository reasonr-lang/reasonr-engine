package appapi

import (
	"net/http/httptest"
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
)

// TestLangTags: a browser's tag picks the texts of its own tag, of its
// region's script for Chinese, then of its language.
func TestLangTags(t *testing.T) {
	ui := &reasonr.UI{Texts: map[string]map[string]string{"de": {}, "zh-Hans": {}, "zh-Hant": {}, "pt-BR": {}}}
	app := &reasonr.UIApp{Language: "en"}
	for header, want := range map[string]string{
		"zh-TW,zh;q=0.9": "zh-Hant", "zh-CN": "zh-Hans", "zh": "zh-Hans", "zh-Hant-HK": "zh-Hant",
		"pt-BR": "pt-BR", "de-AT,de;q=0.8": "de", "fr-FR,en;q=0.5": "en", "": "en",
	} {
		r := httptest.NewRequest("GET", "/app/A", nil)
		r.Header.Set("Accept-Language", header)
		if got := lang(r, ui, app); got != want {
			t.Errorf("%q: %s, want %s", header, got, want)
		}
	}
}
