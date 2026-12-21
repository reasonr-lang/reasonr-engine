package port

import (
	"context"

	"github.com/reasonr-lang/reasonr-engine/port/flags"
)

// ChangeBatch is what one committed unit of work changed (compiler plan
// 0027 §2): the types of the records it wrote, by full name, and with
// ChangeKeys on the records themselves (compiler plan 0058), unless the
// unit wrote too many: then Keys is nil and a receiver takes every record
// of the types as changed.
type ChangeBatch struct {
	Tenant   Tenant
	Position Position
	Types    []string
	Keys     []ChangeKey
}

// ChangeKey is a record a unit wrote: its type by full name, its
// identifier as the compiler's AppendValue writes it, and its new version.
type ChangeKey struct {
	Type    string
	ID      []byte
	Version uint64
}

// ChangeKeys: the change feed carries the keys of the records a unit wrote
// (compiler plan 0058), so the instances' entity caches drop just those.
var ChangeKeys = flags.Declare(&flags.Flag{
	Name: "port.changeKeys", Owner: "reasonr-engine", Since: "0.8.0", On: "0.8.0", Remove: "0.8.2",
	Doc: "The change feed carries the keys and versions of the records a unit wrote, not only their types",
})

// MaxChangeKeys is the most keys a change carries: a unit that writes more
// sends its types only.
const MaxChangeKeys = 256

// ChangeFeed gives the changes committed by every engine instance. A
// gateway reruns live queries on them, and the kernel drops the grants and
// scopes it cached (compiler plan 0029).
type ChangeFeed interface {
	// Changes delivers the batches committed from now on, in commit order
	// per instance. Delivery is at most once: when the channel closes, the
	// subscriber may have missed batches and subscribes again.
	Changes(ctx context.Context) (<-chan ChangeBatch, error)
}
