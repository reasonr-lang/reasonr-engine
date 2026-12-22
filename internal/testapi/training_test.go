package testapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/reasonr-lang/reasonr-engine/port"
)

// TestTraining: POST /_test/training answers the tenant the host's Training
// made with the scenario asked; without Training there are none.
func TestTraining(t *testing.T) {
	api := &API{}
	post := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		api.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/_test/training", strings.NewReader(body)))
		return w
	}
	if w := post(`{}`); w.Code != http.StatusNotFound {
		t.Fatalf("no Training: %d", w.Code)
	}
	var asked, model string
	api.Training = func(_ context.Context, m, scenario string) (port.Tenant, error) {
		asked, model = scenario, m
		return "test-1", nil
	}
	if w := post(`{"scenario": "Two riders"}`); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"tenant":"test-1"`) || asked != "Two riders" {
		t.Fatalf("%d %s, asked %q", w.Code, w.Body.String(), asked)
	}
	if w := post(``); w.Code != http.StatusOK || asked != "" || model != "base" {
		t.Fatalf("an empty body: %d, asked %q of %q", w.Code, asked, model)
	}
	// From a tenant of an extension: a training tenant of it.
	api.tenants = map[port.Tenant]*ephemeral{"test-acme": {model: "acme"}}
	if w := post(`{"from": "test-acme"}`); w.Code != http.StatusOK || model != "acme" {
		t.Fatalf("from an extension's tenant: %d, %q", w.Code, model)
	}
}
