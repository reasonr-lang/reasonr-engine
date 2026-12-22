package kindcore

import (
	"testing"

	"github.com/reasonr-lang/reasonr-engine/port"
)

// TestChangeKeysOwnTheirIDs: the decoded keys of a change signal keep their
// identifiers when the signal's bytes are reused — the arena of its unit of
// work is, while the feed's subscribers read the keys.
func TestChangeKeysOwnTheirIDs(t *testing.T) {
	types := []string{"Shop.Order"}
	b := EncodeChangeKeys(types, []port.ChangeKey{{Type: "Shop.Order", ID: []byte(`"o1"`), Version: 3}})
	keys, err := DecodeChangeKeys(types, b)
	if err != nil || len(keys) != 1 || string(keys[0].ID) != `"o1"` || keys[0].Version != 3 {
		t.Fatalf("decoded: %+v %v", keys, err)
	}
	for i := range b {
		b[i] = 'x'
	}
	if string(keys[0].ID) != `"o1"` {
		t.Fatalf("the key's id changed with the signal's bytes: %q", keys[0].ID)
	}
	if _, err := DecodeChangeKeys(types, []byte{9}); err == nil {
		t.Fatal("a malformed signal")
	}
}
