package appapi_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/codecs"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// TestActAs: an administrator acts as a customer (X-Reasonr-Act-As) in the
// model API and in the customer's app, where a bare id is the app's actor;
// they see what the customer sees. A caller without the role may not, and
// the actor must be one of the model.
func TestActAs(t *testing.T) {
	e := newEnv(t)
	e.ok(e.doAs("POST", "/api/Customer/"+c1+"/SignUp", adminS, "Customer:"+c1, `{"phoneNumber":"+79990000001"}`))
	e.ok(e.doAs("POST", "/api/Customer/"+c1+"/OrderTaxi", adminS, "Customer:"+c1,
		`{"orderId":"`+o1+`","orderRoute":`+ride+`,"requestedClass":"economy"}`))

	// The history names both: the customer acted as and the administrator
	// who did it (the audit, plan 0065).
	a := reasonr.NewArena()
	ti := e.m.Schema().Lookup("Ordering.Customer")
	id, err := codecs.JSONOf(e.m.Schema(), codecs.Options{}).DecodeIDText(a, ti.Ref, c1)
	if err != nil {
		t.Fatal(err)
	}
	hist, _, err := e.store.History(context.Background(), port.DefaultTenant, a, ti.Ref, id, 10, "")
	if err != nil || len(hist) == 0 {
		t.Fatalf("the customer's history: %v %v", hist, err)
	}
	if want := "Ordering.Customer:" + c1 + " impersonated by Ordering.Staff:" + s1; !strings.HasPrefix(hist[0].By, want) {
		t.Fatalf("the history's by: %q, want %q", hist[0].By, want)
	}

	if r := e.do("GET", "/app/Taxi", adminS, ""); r.status != http.StatusForbidden {
		t.Fatalf("an administrator enters the customers' app as themselves: %d", r.status)
	}
	m := e.ok(e.doAs("GET", "/app/Taxi", adminS, c1, ""))
	if m.body["actor"] != "Ordering.Customer" {
		t.Fatalf("the manifest names the actor acted as: %v", m.body["actor"])
	}
	own := e.ok(e.do("GET", "/app/Taxi/MyOrders", customer, ""))
	acted := e.ok(e.doAs("GET", "/app/Taxi/MyOrders", adminS, c1, ""))
	if own.raw != acted.raw {
		t.Fatalf("acting as the customer shows another screen:\n%s\n%s", own.raw, acted.raw)
	}

	if r := e.doAs("GET", "/app/Taxi", support, c1, ""); r.status != http.StatusForbidden {
		t.Fatalf("a caller without the role acts as a customer: %d", r.status)
	}
	if r := e.doAs("POST", "/api/Customer/"+c1+"/SignUp", customer, "Customer:"+c1, `{"phoneNumber":"+79990000002"}`); r.status != http.StatusForbidden {
		t.Fatalf("a customer acts as another actor: %d", r.status)
	}
	if r := e.doAs("GET", "/app/Taxi", adminS, "Nope:"+c1, ""); r.status != http.StatusUnauthorized {
		t.Fatalf("acting as a type that is not an actor: %d", r.status)
	}
	if r := e.doAs("GET", "/app/Taxi", adminS, "Customer:not-a-uuid", ""); r.status != http.StatusUnauthorized {
		t.Fatalf("acting as a malformed id: %d", r.status)
	}
}
