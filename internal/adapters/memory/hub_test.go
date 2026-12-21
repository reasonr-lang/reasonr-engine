package memory

import (
	"context"
	"testing"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
)

// TestHubRole: a notification to a role's name reaches the subscribers to
// that name and no actor's subscription (compiler plan 0027).
func TestHubRole(t *testing.T) {
	h := NewHub(false)
	ctx := context.Background()
	a := reasonr.NewArena()
	role, err := h.Subscribe(ctx, Tenant, a, a.String("dispatcher"))
	if err != nil {
		t.Fatal(err)
	}
	defer role.Close()
	other, err := h.Subscribe(ctx, Tenant, a, a.String("clerk"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	n := reasonr.Notification{Owner: 1, Name: 0, Args: a.End(reasonr.KindRecord, 0, a.Mark()).Record(), To: a.String("dispatcher")}
	if err := h.Publish(ctx, Tenant, a, []reasonr.Notification{n}); err != nil {
		t.Fatal(err)
	}
	select {
	case d := <-role.C():
		if got := d.Arena.Text(d.Notification.To); got != "dispatcher" {
			t.Fatalf("delivered to %q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("the role's subscriber got nothing")
	}
	select {
	case d := <-other.C():
		t.Fatalf("another role got %v", d.Notification)
	default:
	}
}
