package entitycache

import (
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
)

// TestCache: the read–change race — a read older than a known change is
// not put; a change drops only older records; a clear cuts off the reads
// begun before it; a tenant's types, a tenant and a new program drop what
// they name; the size evicts the oldest.
func TestCache(t *testing.T) {
	c := New(1 << 20)
	c.Changed("k", 5)
	c.Put(c.Epoch(), "t", 1, "k", 4, true, []byte("v4"))
	if _, _, _, ok := c.Get("k"); ok {
		t.Fatal("version 4 is put after change 5")
	}
	c.Put(c.Epoch(), "t", 1, "k", 5, true, []byte("v5"))
	c.Changed("k", 5) // a late change of the same version
	if data, v, _, ok := c.Get("k"); !ok || v != 5 || string(data) != "v5" {
		t.Fatalf("version 5: %q %d %v", data, v, ok)
	}
	c.Changed("k", 6)
	if _, _, _, ok := c.Get("k"); ok {
		t.Fatal("version 5 is left after change 6")
	}
	epoch := c.Epoch()
	c.Clear()
	c.Put(epoch, "t", 1, "k", 6, true, []byte("v6"))
	if _, _, _, ok := c.Get("k"); ok {
		t.Fatal("a read begun before the clear is put")
	}
	c.Put(c.Epoch(), "t", 1, "k", 6, true, []byte("v6"))
	c.Put(c.Epoch(), "t", 2, "k2", 1, true, []byte("other type"))
	c.Put(c.Epoch(), "u", 1, "x", 1, true, []byte("x"))
	c.DropTypes("t", map[reasonr.TypeRef]bool{1: true})
	if _, _, _, ok := c.Get("k"); ok {
		t.Fatal("a record of the changed type is left")
	}
	if _, _, _, ok := c.Get("k2"); !ok {
		t.Fatal("a record of another type is dropped")
	}
	c.DropTenant("t", DropForget)
	if _, _, _, ok := c.Get("k2"); ok {
		t.Fatal("a record of the forgetting tenant is left")
	}
	if _, _, _, ok := c.Get("x"); !ok {
		t.Fatal("a record of another tenant is dropped")
	}
	c.Program("u", 1)
	c.Program("u", 1)
	if _, _, _, ok := c.Get("x"); !ok {
		t.Fatal("the same program dropped the tenant")
	}
	c.Program("u", 2)
	if _, _, _, ok := c.Get("x"); ok {
		t.Fatal("a new program kept the old one's records")
	}
	c.Put(c.Epoch(), "u", 1, "y", 1, true, []byte("y"))
	c.Drop("y", DropStale)
	if st := c.Stats(); st.Dropped[DropStale] != 1 || st.Dropped[DropForget] != 1 || st.Dropped[DropChange] != 2 || st.Hits == 0 || st.Misses == 0 {
		t.Errorf("stats %+v", st)
	}
	c.Reach("u", 7)
	if !c.Reached("u", 7) || c.Reached("u", 8) || c.Reached("v", 1) {
		t.Error("reached")
	}
	small := New(shards * 1000)
	for i := range 1000 {
		small.Put(small.Epoch(), "t", 1, string(rune('a'+i%26))+string(rune(i)), 1, true, make([]byte, 100))
	}
	if b := small.Stats().Bytes; b > shards*1000 {
		t.Fatalf("the cache has %d bytes with the limit %d", b, shards*1000)
	}
	if New(0) != nil {
		t.Error("a cache of no bytes")
	}
}

// TestKey: keys of different tenants, types and identifiers differ.
func TestKey(t *testing.T) {
	a := reasonr.NewArena()
	id := reasonr.ID(3, reasonr.UUID([16]byte{1}))
	keys := map[string]bool{Key("t", a, 3, id): true, Key("t1", a, 3, id): true, Key("t", a, 4, id): true,
		Key("t", a, 3, reasonr.ID(3, reasonr.UUID([16]byte{2}))): true}
	if len(keys) != 4 {
		t.Errorf("keys collide: %v", keys)
	}
	if n, err := ParseSize("256MB"); err != nil || n != 256<<20 {
		t.Errorf("256MB: %d %v", n, err)
	}
	if _, err := ParseSize("lots"); err == nil {
		t.Error("a size of words")
	}
}
