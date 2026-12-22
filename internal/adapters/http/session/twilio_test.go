package session_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/session"
)

// TestTwilioVerify: a code is sent and checked through Twilio Verify's
// API: the service, the basic auth, approved or not, a gone verification.
func TestTwilioVerify(t *testing.T) {
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, _ := r.BasicAuth()
		_ = r.ParseForm()
		switch {
		case user != "AC1" || pass != "secret":
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/v2/Services/VA1/Verifications" && r.PostForm.Get("Channel") == "sms":
			sent = append(sent, r.PostForm.Get("To"))
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"status":"pending"}`))
		case r.URL.Path == "/v2/Services/VA1/VerificationCheck" && r.PostForm.Get("To") == "+15125550101":
			status := "pending"
			if r.PostForm.Get("Code") == "123456" {
				status = "approved"
			}
			_, _ = w.Write([]byte(`{"status":"` + status + `"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	v := &session.TwilioVerify{Account: "AC1", Token: "secret", Service: "VA1", URL: srv.URL}
	ctx := context.Background()
	if err := v.Send(ctx, "+15125550101"); err != nil || len(sent) != 1 {
		t.Fatalf("send: %v %v", sent, err)
	}
	for code, want := range map[string]bool{"123456": true, "000000": false} {
		if ok, err := v.Check(ctx, "+15125550101", code); err != nil || ok != want {
			t.Errorf("check %s: %v %v", code, ok, err)
		}
	}
	if ok, err := v.Check(ctx, "+15125550199", "123456"); err != nil || ok {
		t.Errorf("a gone verification: %v %v", ok, err)
	}
	bad := &session.TwilioVerify{Account: "AC1", Token: "wrong", Service: "VA1", URL: srv.URL}
	if err := bad.Send(ctx, "+15125550101"); err == nil {
		t.Error("a refused send: no error")
	}
}
