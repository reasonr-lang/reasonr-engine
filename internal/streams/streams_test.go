package streams

import "testing"

func TestHub(t *testing.T) {
	h := New()
	k := Key{Tenant: "t", Stream: "Llm.output", ID: `"r1"`}
	if n := h.Publish(k, "lost"); n != 0 {
		t.Fatalf("a chunk nobody listens to reached %d", n)
	}
	a, endA := h.Subscribe(k)
	b, endB := h.Subscribe(k)
	other, endOther := h.Subscribe(Key{Tenant: "t", Stream: "Llm.output", ID: `"r2"`})
	defer endOther()
	if n := h.Publish(k, "Hel"); n != 2 {
		t.Fatalf("published to %d", n)
	}
	h.Publish(k, "lo")
	if got := <-a + <-a; got != "Hello" {
		t.Fatalf("a got %q", got)
	}
	if got := <-b; got != "Hel" {
		t.Fatalf("b got %q", got)
	}
	select {
	case x := <-other:
		t.Fatalf("another record's subscriber got %q", x)
	default:
	}
	endA()
	endA()
	if _, open := <-a; open {
		t.Fatal("the channel is open after the end")
	}
	if n := h.Subscribers(); n != 2 {
		t.Fatalf("subscribers: %d", n)
	}
	// A slow subscriber loses chunks, the others get them.
	for i := 0; i < Buffer+10; i++ {
		h.Publish(k, "x")
	}
	n := len(b)
	endB()
	if n != Buffer {
		t.Fatalf("the slow subscriber holds %d", n)
	}
	if h.Subscribers() != 1 {
		t.Fatal("the subscriptions of the record stay")
	}
}
