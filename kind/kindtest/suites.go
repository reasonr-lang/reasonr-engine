package kindtest

import (
	"context"
	"strings"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	"github.com/reasonr-lang/reasonr-engine/internal/conformance"
	"github.com/reasonr-lang/reasonr-engine/internal/host"
	"github.com/reasonr-lang/reasonr-engine/internal/kernel"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/pii"
	"github.com/reasonr-lang/reasonr-engine/internal/rows"
	"github.com/reasonr-lang/reasonr-engine/internal/testmodels"
	"github.com/reasonr-lang/reasonr-engine/internal/testrun"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// The conformance suites every adapter of a port runs, and their models.
type (
	// Stores are the ports of one store under test; Factory makes them.
	Stores            = conformance.Stores
	Factory           = conformance.Factory
	ProjectionFactory = conformance.ProjectionFactory
	HubFactory        = conformance.HubFactory
	PublisherFactory  = conformance.PublisherFactory
	// Received is a bus message as the test read it from the broker.
	Received = conformance.Received
)

// The tenants and the start time of the conformance suites.
const (
	T1 = conformance.T1
	T2 = conformance.T2
)

// StartTime is the start time of the suites' clock.
var StartTime = conformance.Start

var (
	RunUnitStore       = conformance.RunUnitStore
	RunRequests        = conformance.RunRequests
	RunPersonal        = conformance.RunPersonal
	RunProjectionStore = conformance.RunProjectionStore
	RunEntitySink      = conformance.RunEntitySink
	RunHub             = conformance.RunHub
	RunStateTransfer   = conformance.RunStateTransfer
	// Machine and PersonalMachine are the models of the suites.
	Machine         = conformance.Machine
	PersonalMachine = conformance.PersonalMachine
	// ExecutorHistory runs one history of calls on executors and gives the
	// responses; CompareHistories compares two (executor conformance).
	ExecutorHistory  = conformance.ExecutorHistory
	CompareHistories = conformance.CompareHistories
)

// ModelDir is the sources of an example model: taxi, bank (the compiler's
// examples) or a model of the engine's own tests. Modules is the
// REASONR_MODULES value for copies of the taxi outside its directory.
var (
	ModelDir = testmodels.Dir
	Modules  = testmodels.Modules
)

// RowStore is a row store (port.RowStore) seen as model values, as the
// engine sees it: the store tests of an adapter run on it.
type RowStore interface {
	kind.UnitStore
	kind.TimerSource
	kind.EffectSource
	kind.ProjectionStore
	kind.EntitySink
	// EnsureSchema and LastSchema bring the store to a model schema.
	EnsureSchema(ctx context.Context, model string, s *reasonr.Schema, tenants []port.Tenant) error
	LastSchema(ctx context.Context, model string) (*reasonr.Schema, error)
	// Append writes the events of units to the event store.
	Append(ctx context.Context, units []kind.CommittedUnit) error
	// Unwrap gives the adapter's store; Close closes it.
	Unwrap() any
	Close() error
}

// Rows wraps the row store s by the catalog c; kms wraps the tenant keys
// of personal data (MemoryKMS in tests).
func Rows(s port.RowStore, c kind.Catalog, kms port.KMS) RowStore {
	return rows.New(s, c, rows.Options{KMS: kms})
}

// MemoryKMS is a KMS with a master key in memory.
func MemoryKMS() port.KMS { return pii.NewMemoryKMS() }

// NewPrograms is an empty catalog of tenant models; NewKernel a kernel
// over a store; NewClock a clock that starts at start.
func NewPrograms() kind.Programs                         { return kernel.NewPrograms() }
func NewKernel(c kind.KernelConfig) (kind.Kernel, error) { return host.NewKernel(c) }
func NewClock(start time.Time) port.Clock                { return memory.NewClock(start) }

// DefaultNow is the default start time of the in-memory engine's clock.
var DefaultNow = memory.DefaultNow

// MemoryStore is an in-memory store of the catalog c.
func MemoryStore(c kind.Catalog) kind.MemoryStore { return memory.NewStore(c) }

// Backend is a store the model tests run on (RunModelTests).
type Backend = memory.Backend

// RunModelTests runs the tests of the model m on the in-memory engine over
// the stores backend makes (with the determinism check): the number of
// tests, of failed ones and the report text.
func RunModelTests(ctx context.Context, m *reasonr.Model, backend func(kind.Catalog) Backend) (tests, failed int, text string, err error) {
	rep, err := testrun.Run(ctx, m, testrun.Options{CheckDeterminism: true, Backend: backend})
	if err != nil {
		return 0, 0, "", err
	}
	var b strings.Builder
	_ = testrun.WriteText(&b, rep, true)
	return len(rep.Tests), rep.Failed(), b.String(), nil
}
