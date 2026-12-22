package obs

import (
	"context"
	"os"
	"runtime/metrics"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/reasonr-lang/reasonr-engine/internal/entitycache"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// Process reads the process's own metrics at each scrape: goroutines, the
// Go heap and its limit, the collector's pauses, CPU and resident memory,
// and the readiness. ready is nil for a process always ready.
type Process struct {
	m     port.Metrics
	ready func(context.Context) error

	mu      sync.Mutex
	pauses  float64           // the collector's pauses already added
	cpu     float64           // CPU seconds already added
	cache   entitycache.Stats // the entity caches' counters already added
	samples []metrics.Sample
}

// NewProcess registers the process metrics in m.
func NewProcess(m port.Metrics, ready func(context.Context) error) *Process {
	return &Process{m: m, ready: ready, samples: []metrics.Sample{
		{Name: "/sched/goroutines:goroutines"},
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/gc/gomemlimit:bytes"},
		{Name: "/sched/pauses/total/gc:seconds"},
	}}
}

// Up marks the process's roles as running.
func (p *Process) Up(roles []string) {
	g := GaugeOf(p.m, Up)
	for _, r := range roles {
		g.Set(1, r)
	}
}

// Collect sets the metrics; the metrics' handler calls it before each scrape.
func (p *Process) Collect() {
	p.mu.Lock()
	defer p.mu.Unlock()
	metrics.Read(p.samples)
	if v := p.samples[0].Value; v.Kind() == metrics.KindUint64 {
		GaugeOf(p.m, GoGoroutines).Set(float64(v.Uint64()))
	}
	if v := p.samples[1].Value; v.Kind() == metrics.KindUint64 {
		GaugeOf(p.m, GoHeapBytes).Set(float64(v.Uint64()))
	}
	if v := p.samples[2].Value; v.Kind() == metrics.KindUint64 {
		limit := v.Uint64()
		if limit == 1<<63-1 { // math.MaxInt64: no limit
			limit = 0
		}
		GaugeOf(p.m, GoMemoryLimitBytes).Set(float64(limit))
	}
	if v := p.samples[3].Value; v.Kind() == metrics.KindFloat64Histogram {
		total := histogramSum(v.Float64Histogram())
		CounterOf(p.m, GoGCPauseSeconds).Add(total - p.pauses)
		p.pauses = max(p.pauses, total)
	}
	var ru syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &ru) == nil {
		cpu := tv(ru.Utime) + tv(ru.Stime)
		CounterOf(p.m, ProcessCPUSeconds).Add(cpu - p.cpu)
		p.cpu = max(p.cpu, cpu)
	}
	if rss := resident(); rss > 0 {
		GaugeOf(p.m, ProcessResidentBytes).Set(rss)
	}
	ready := 1.0
	if p.ready != nil && p.ready(context.Background()) != nil {
		ready = 0
	}
	GaugeOf(p.m, Ready).Set(ready)
	if st := entitycache.Totals(); st.Hits+st.Misses > 0 || st.Bytes > 0 {
		CounterOf(p.m, CacheHitsTotal).Add(float64(st.Hits - min(p.cache.Hits, st.Hits)))
		CounterOf(p.m, CacheMissesTotal).Add(float64(st.Misses - min(p.cache.Misses, st.Misses)))
		GaugeOf(p.m, CacheBytes).Set(float64(st.Bytes))
		for _, r := range entitycache.Reasons() {
			if d := st.Dropped[r] - min(p.cache.Dropped[r], st.Dropped[r]); d > 0 {
				CounterOf(p.m, CacheDroppedTotal).Add(float64(d), r)
			}
		}
		p.cache = st
	}
}

func tv(t syscall.Timeval) float64 { return float64(t.Sec) + float64(t.Usec)/1e6 }

// histogramSum approximates a runtime histogram's sum by its buckets'
// lower bounds.
func histogramSum(h *metrics.Float64Histogram) float64 {
	var sum float64
	for i, c := range h.Counts {
		lo := h.Buckets[i]
		if lo < 0 || lo != lo || lo > 1e300 {
			continue
		}
		sum += float64(c) * lo
	}
	return sum
}

// resident is the resident memory from /proc (Linux); 0 elsewhere.
func resident() float64 {
	b, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0
	}
	f := strings.Fields(string(b))
	if len(f) < 2 {
		return 0
	}
	pages, err := strconv.ParseFloat(f[1], 64)
	if err != nil {
		return 0
	}
	return pages * float64(os.Getpagesize())
}
