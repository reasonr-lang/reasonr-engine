// Package obs is the engine's observability (compiler plan 0048): the
// catalog of its metrics, the meter the kernel, the dispatchers and the
// transports count through, and the rules shipped with the monitoring
// stack (the percentiles, the alerts). A metric exists to detect and
// investigate an incident: it counts what the application and the engine
// do, labelled by the model's names and the outcome, never by a business
// value. Every metric of the catalog names what reads it: an alert, a
// runbook or a dashboard.
package obs

// Kind is a metric's type.
type Kind string

const (
	Counter   Kind = "counter"
	Histogram Kind = "histogram"
	Gauge     Kind = "gauge"
)

// Def is a metric of the catalog.
type Def struct {
	Name string
	Kind Kind
	Help string
	// Labels are the metric's labels; the meter adds "tenant" to those
	// marked PerTenant when the environment opts in.
	Labels    []string
	PerTenant bool
	Buckets   []float64 // a histogram's bounds, in seconds or bytes
	// Percentiles: the shipped recording rules give p50, p80, p95 and
	// p99 of the histogram by its labels.
	Percentiles bool
	// Area is the row of the plan's table the metric belongs to.
	Area string
	// ReadBy is what reads the metric: an alert, a runbook or a dashboard.
	ReadBy string
}

// Bounds of the histograms.
var (
	// CallBuckets are the durations of calls, in seconds: from 0.5 ms to 10 s.
	CallBuckets = []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}
	// SlowBuckets are durations that may take minutes: deliveries, lateness.
	SlowBuckets = []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 300, 900, 3600}
	// ByteBuckets are sizes, in bytes: from 1 KiB to 1 GiB.
	ByteBuckets = []float64{1 << 10, 16 << 10, 128 << 10, 1 << 20, 8 << 20, 64 << 20, 256 << 20, 1 << 30}
)

// The names of the catalog's metrics.
const (
	CommandsTotal        = "reasonr_commands_total"
	CommandSeconds       = "reasonr_command_seconds"
	PrepareSeconds       = "reasonr_command_prepare_seconds"
	ConflictsTotal       = "reasonr_command_conflicts_total"
	QueriesTotal         = "reasonr_queries_total"
	QuerySeconds         = "reasonr_query_seconds"
	LiveSubscribers      = "reasonr_query_live_subscribers"
	ErrorsTotal          = "reasonr_errors_total"
	ScreensTotal         = "reasonr_ui_receipts_total"
	ScreenSeconds        = "reasonr_ui_first_data_seconds"
	NotificationsTotal   = "reasonr_notifications_total"
	NotificationSeconds  = "reasonr_notification_delivery_seconds"
	TimersTotal          = "reasonr_timers_total"
	TimerLateSeconds     = "reasonr_timer_late_seconds"
	RequestsTotal        = "reasonr_requests_total"
	RequestSeconds       = "reasonr_request_seconds"
	HandledTotal         = "reasonr_effects_handled_total"
	DeadTotal            = "reasonr_effects_dead_total"
	OutboxTrimmedTotal   = "reasonr_outbox_trimmed_total"
	BusTotal             = "reasonr_bus_messages_total"
	BusSeconds           = "reasonr_bus_publish_seconds"
	SignInsTotal         = "reasonr_signins_total"
	SessionsTotal        = "reasonr_sessions_total"
	FilesTotal           = "reasonr_files_total"
	FileBytes            = "reasonr_file_bytes"
	LagSeconds           = "reasonr_lag_seconds"
	DependencySeconds    = "reasonr_dependency_seconds"
	DependencyErrors     = "reasonr_dependency_errors_total"
	HTTPRequestsTotal    = "reasonr_http_requests_total"
	HTTPRequestSeconds   = "reasonr_http_request_seconds"
	APICallsTotal        = "reasonr_api_calls_total"
	Up                   = "reasonr_up"
	Ready                = "reasonr_ready"
	GoGoroutines         = "go_goroutines"
	GoHeapBytes          = "go_memory_heap_bytes"
	GoMemoryLimitBytes   = "go_memory_limit_bytes"
	GoGCPauseSeconds     = "go_gc_pause_seconds_total"
	ProcessCPUSeconds    = "process_cpu_seconds_total"
	ProcessResidentBytes = "process_resident_memory_bytes"
	CacheHitsTotal       = "reasonr_cache_hits_total"
	CacheMissesTotal     = "reasonr_cache_misses_total"
	CacheBytes           = "reasonr_cache_bytes"
	CacheDroppedTotal    = "reasonr_cache_dropped_total"
)

// Catalog is every metric the engine and its adapters write. The other
// engine kind adds its own through Extend, under the same rules.
var Catalog = []Def{
	{Name: CommandsTotal, Kind: Counter, Area: "Commands", PerTenant: true,
		Help: "Commands by method and outcome: ok, rejected, conflict, forbidden, unavailable, failed.", Labels: []string{"method", "outcome"},
		ReadBy: "alert ReasonrErrorBudgetBurn (the share not ok and not rejected); dashboard Commands"},
	{Name: CommandSeconds, Kind: Histogram, Area: "Commands", PerTenant: true, Buckets: CallBuckets, Percentiles: true,
		Help: "The whole call of a command: its checks, prepare, unit of work and commit.", Labels: []string{"method"},
		ReadBy: "alert ReasonrCommandSlow (p99 over the objective); dashboard Commands"},
	{Name: PrepareSeconds, Kind: Histogram, Area: "Commands", PerTenant: true, Buckets: CallBuckets, Percentiles: true,
		Help: "The prepare block of a command, apart.", Labels: []string{"method"},
		ReadBy: "runbook command-slow (is prepare the slow part); dashboard Commands"},
	{Name: ConflictsTotal, Kind: Counter, Area: "Commands", PerTenant: true,
		Help: "Repeats of a command on a version conflict.", Labels: []string{"method"},
		ReadBy: "runbook command-slow (contention on one record); dashboard Commands"},
	{Name: QueriesTotal, Kind: Counter, Area: "Queries", PerTenant: true,
		Help: "Queries by method and outcome: ok, rejected, forbidden, unavailable, failed.", Labels: []string{"method", "outcome"},
		ReadBy: "alert ReasonrErrorBudgetBurn; dashboard Queries"},
	{Name: QuerySeconds, Kind: Histogram, Area: "Queries", PerTenant: true, Buckets: CallBuckets, Percentiles: true,
		Help: "The duration of a query.", Labels: []string{"method"},
		ReadBy: "alert ReasonrQuerySlow (p99 over the objective); dashboard Queries"},
	{Name: LiveSubscribers, Kind: Gauge, Area: "Queries",
		Help: "Subscribers of live queries in the process.", Labels: []string{"method"},
		ReadBy: "runbook live-queries (a surge of reruns); dashboard Queries"},
	{Name: ErrorsTotal, Kind: Counter, Area: "Errors", PerTenant: true,
		Help:   "Errors by code and the method that raised them: the model's by Type.name, the engine's (conflict, forbidden, invalidArgument, unavailable, timeout) and the internal ones by kind.",
		Labels: []string{"code", "method"},
		ReadBy: "alert ReasonrInternalErrors (code internal.*); runbook errors (which method, which code); dashboard Errors"},
	{Name: ScreensTotal, Kind: Counter, Area: "Screens",
		Help: "What reached the users of the apps, counted by the runtimes: screens opened, errors and notifications shown, failed loads and commands, crashes.", Labels: []string{"app", "kind", "name"},
		ReadBy: "alert ReasonrAppCrashes (kind crash); runbook screens; dashboard Apps"},
	{Name: ScreenSeconds, Kind: Histogram, Area: "Screens", Buckets: SlowBuckets, Percentiles: true,
		Help: "A screen's time from opening to its first data, measured by the runtime.", Labels: []string{"app", "name"},
		ReadBy: "alert ReasonrScreenSlow; dashboard Apps"},
	{Name: NotificationsTotal, Kind: Counter, Area: "Notifications", PerTenant: true,
		Help: "Notifications by notification, channel (app, push, bus) and outcome: sent, delivered, failed, dropped.", Labels: []string{"notification", "channel", "outcome"},
		ReadBy: "alert ReasonrNotificationsFailing; dashboard Notifications"},
	{Name: NotificationSeconds, Kind: Histogram, Area: "Notifications", Buckets: SlowBuckets, Percentiles: true,
		Help: "From the unit of work's commit to a notification's delivery.", Labels: []string{"channel"},
		ReadBy: "runbook notifications; dashboard Notifications"},
	{Name: TimersTotal, Kind: Counter, Area: "Timers", PerTenant: true,
		Help: "Fired timers by timer and outcome: ok, rejected, failed, dead, forgotten.", Labels: []string{"timer", "outcome"},
		ReadBy: "alert ReasonrTimersFailing (failed and dead); dashboard Timers"},
	{Name: TimerLateSeconds, Kind: Histogram, Area: "Timers", PerTenant: true, Buckets: SlowBuckets, Percentiles: true,
		Help: "How late a timer fired against its due time.", Labels: []string{"timer"},
		ReadBy: "alert ReasonrTimersLate; dashboard Timers"},
	{Name: RequestsTotal, Kind: Counter, Area: "External requests", PerTenant: true,
		Help: "External request attempts by system, method and outcome: delivered, retry, expired, forgotten, dropped.", Labels: []string{"system", "method", "outcome"},
		ReadBy: "alert ReasonrRequestsFailing (retry and dropped); runbook external-system; dashboard Integrations"},
	{Name: RequestSeconds, Kind: Histogram, Area: "External requests", PerTenant: true, Buckets: CallBuckets, Percentiles: true,
		Help: "The duration of an external request's attempt, the transport's call.", Labels: []string{"system", "method"},
		ReadBy: "runbook external-system (is the system slow); dashboard Integrations"},
	{Name: HandledTotal, Kind: Counter, Area: "Reactions and projections",
		Help: "Units of work the effect stream's consumers handled, by consumer and outcome: ok, failed (retried).", Labels: []string{"consumer", "outcome"},
		ReadBy: "alert ReasonrConsumerFailing; dashboard Effects"},
	{Name: DeadTotal, Kind: Counter, Area: "Reactions and projections",
		Help: "Dead letters by consumer.", Labels: []string{"consumer"},
		ReadBy: "alert ReasonrDeadLetters; runbook dead-letters"},
	{Name: OutboxTrimmedTotal, Kind: Counter, Area: "Reactions and projections",
		Help:   "Outbox entries deleted after every consumer processed them.",
		ReadBy: "runbook outbox-growing (nothing trimmed while units commit)"},
	{Name: BusTotal, Kind: Counter, Area: "The bus",
		Help: "Bus messages by topic and outcome: published, consumed, failed (retried), dropped.", Labels: []string{"topic", "outcome"},
		ReadBy: "alert ReasonrBusFailing; dashboard Effects"},
	{Name: BusSeconds, Kind: Histogram, Area: "The bus", Buckets: CallBuckets, Percentiles: true,
		Help: "Time to publish a batch to the bus, by kind: event, notification.", Labels: []string{"kind"},
		ReadBy: "runbook bus (is the broker slow); dashboard Effects"},
	{Name: SignInsTotal, Kind: Counter, Area: "Sign-in and sessions", PerTenant: true,
		Help: "Sign-ins by method (password, phone, token, machine) and outcome: ok, failed.", Labels: []string{"method", "outcome"},
		ReadBy: "alert ReasonrSignInsFailing; dashboard Access"},
	{Name: SessionsTotal, Kind: Counter, Area: "Sign-in and sessions", PerTenant: true,
		Help: "Sessions by event: refreshed, revoked, expired; calls refused for a missing permission (refused).", Labels: []string{"event"},
		ReadBy: "runbook access (a surge of refusals after an update); dashboard Access"},
	{Name: FilesTotal, Kind: Counter, Area: "Files", PerTenant: true,
		Help: "Uploads and downloads by outcome: ok, failed, refused.", Labels: []string{"op", "outcome"},
		ReadBy: "alert ReasonrFilesFailing; dashboard Files"},
	{Name: FileBytes, Kind: Histogram, Area: "Files", Buckets: ByteBuckets,
		Help: "The size of uploaded and downloaded files.", Labels: []string{"op"},
		ReadBy: "runbook files (a surge of large uploads); dashboard Files"},
	{Name: LagSeconds, Kind: Gauge, Area: "Lags",
		Help:   "The age in seconds of the oldest item not yet handled, by queue (effects, timers, requests, notifications, projections, analytics) and consumer.",
		Labels: []string{"queue", "consumer"},
		ReadBy: "alert ReasonrLag (over the queue's limit); runbook lag; dashboard Lags"},
	{Name: DependencySeconds, Kind: Histogram, Area: "Dependencies", Buckets: CallBuckets, Percentiles: true,
		Help: "Calls of the stores, the bus, the KMS and the file store by dependency and operation.", Labels: []string{"dependency", "op"},
		ReadBy: "runbook dependency (which store is slow); dashboard Dependencies"},
	{Name: DependencyErrors, Kind: Counter, Area: "Dependencies",
		Help: "Failed calls of the dependencies by dependency and operation (conflicts and missing rows are not failures).", Labels: []string{"dependency", "op"},
		ReadBy: "alert ReasonrDependencyFailing; runbook dependency"},
	{Name: HTTPRequestsTotal, Kind: Counter, Area: "Ingress",
		Help: "HTTP requests by route and response code.", Labels: []string{"route", "code"},
		ReadBy: "alert ReasonrAvailability (the share of 5xx); dashboard Environment"},
	{Name: HTTPRequestSeconds, Kind: Histogram, Area: "Ingress", Buckets: CallBuckets, Percentiles: true,
		Help: "HTTP response time by route.", Labels: []string{"route"},
		ReadBy: "dashboard Environment"},
	{Name: APICallsTotal, Kind: Counter, Area: "Ingress",
		Help: "External API calls by method and client version (RFC §31.3.1).", Labels: []string{"method", "version"},
		ReadBy: "runbook retire-api-version (no client of the version calls any more)"},
	{Name: Up, Kind: Gauge, Area: "Processes",
		Help: "1 — the process runs, by role.", Labels: []string{"role"},
		ReadBy: "alert ReasonrDown; dashboard Environment"},
	{Name: Ready, Kind: Gauge, Area: "Processes",
		Help:   "1 — the process is ready to serve (its kind caught up).",
		ReadBy: "alert ReasonrNotReady; dashboard Environment"},
	{Name: CacheHitsTotal, Kind: Counter, Area: "Processes",
		Help:   "Records the entity cache served by identifier (compiler plan 0058).",
		ReadBy: "dashboard Processes (the cache's share of reads)"},
	{Name: CacheMissesTotal, Kind: Counter, Area: "Processes",
		Help:   "Reads by identifier the entity cache did not have: the store read them.",
		ReadBy: "dashboard Processes (the cache's share of reads)"},
	{Name: CacheBytes, Kind: Gauge, Area: "Processes",
		Help:   "Bytes in the entity cache (the engine kind's cache setting).",
		ReadBy: "dashboard Processes"},
	{Name: CacheDroppedTotal, Kind: Counter, Area: "Processes",
		Help: "Records that left the entity cache by reason: change, conflict, stale, forget, epoch, size.", Labels: []string{"reason"},
		ReadBy: "dashboard Processes (stale and conflict are commands that read again from the store)"},
	{Name: GoGoroutines, Kind: Gauge, Area: "Processes",
		Help:   "Goroutines of the process.",
		ReadBy: "runbook process (a leak of goroutines); dashboard Processes"},
	{Name: GoHeapBytes, Kind: Gauge, Area: "Processes",
		Help:   "Bytes of the Go heap in use.",
		ReadBy: "alert ReasonrMemoryHigh (with the limit); dashboard Processes"},
	{Name: GoMemoryLimitBytes, Kind: Gauge, Area: "Processes",
		Help:   "The Go memory limit (GOMEMLIMIT); 0 — none.",
		ReadBy: "alert ReasonrMemoryHigh; dashboard Processes"},
	{Name: GoGCPauseSeconds, Kind: Counter, Area: "Processes",
		Help:   "The collector's stop-the-world pauses, in seconds.",
		ReadBy: "runbook process (latency from the collector); dashboard Processes"},
	{Name: ProcessCPUSeconds, Kind: Counter, Area: "Processes",
		Help:   "CPU time of the process, user and system, in seconds.",
		ReadBy: "alert ReasonrCPUSaturated; dashboard Processes"},
	{Name: ProcessResidentBytes, Kind: Gauge, Area: "Processes",
		Help:   "The process's resident memory, in bytes.",
		ReadBy: "dashboard Processes"},
}

// Extend adds an engine kind's or an adapter's metrics to the catalog;
// a name already there is not added again.
//
//deadcode:keep an engine kind's API, called outside the release's public modules
func Extend(defs ...Def) {
	for _, d := range defs {
		if Lookup(d.Name) == nil {
			Catalog = append(Catalog, d)
		}
	}
}

// Lookup returns the metric by name, or nil.
func Lookup(name string) *Def {
	for i := range Catalog {
		if Catalog[i].Name == name {
			return &Catalog[i]
		}
	}
	return nil
}
