package appapi_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	reasonr "github.com/reasonr-lang/reasonr-compiler"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/auth"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/appapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/httpapi"
	"github.com/reasonr-lang/reasonr-engine/internal/adapters/memory"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
)

// reportModel is a report screen (compiler plan 0047): charts over a page
// of an aggregate search and a download of a stream.
const reportModel = `role admin

enum Class
  economy
  comfort

value Period
  from date
  to date

value DayClassRow
  day date
  classCode Class
  rides int
  fares decimal

aggregate Ride
  id uuid
  status string

  command(admin) Complete(classCode Class, amount decimal)
    completed(classCode: classCode, amount: amount)

  event completed(classCode Class, amount decimal)
    status = "completed"

  ## Completed rides and fares by day and class
  query(admin) ByDay(period Period, pageReq PageRequest, z zone = callerZone) page<DayClassRow>
    return [Ride.completed]
      .where(committedAt >= period.from.at(time"00:00", z) && committedAt < period.to.addDays(1).at(time"00:00", z))
      .group(day: committedAt.dateIn(z), classCode: classCode)
      .sort(day, classCode)
      .page(pageReq)
      .select(DayClassRow(day: day, classCode: classCode, rides: count(), fares: sum(amount)))

  ## Every day and class of a period, for a download
  query(admin) Export(period Period, z zone = callerZone) stream<DayClassRow>
    return [Ride.completed]
      .where(committedAt >= period.from.at(time"00:00", z) && committedAt < period.to.addDays(1).at(time"00:00", z))
      .group(day: committedAt.dateIn(z), classCode: classCode)
      .select(DayClassRow(day: day, classCode: classCode, rides: count(), fares: sum(amount)))

@title("Rides by day")
screen Report
  LineChart(Ride.ByDay, x: day, y: rides, y2: fares)
    Filters
      period(PeriodInput)
  BarChart(Ride.ByDay, x: day, y: rides, stacked: true)
  PivotTable(Ride.ByDay, rows: day, columns: classCode, amount: rides)
  Funnel(Ride.ByDay, stage: classCode, amount: rides)
  ExportButton(Ride.Export, format: "csv")
    Filters
      period(PeriodInput)

actor Staff
  id uuid

app(Staff, admin) Office
  Menu
    Report
`

// TestStreamPlace: a place of a stream query is not read with the screen;
// asked with a format, it answers the file of its rows.
func TestStreamPlace(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "model.rr"), []byte(reportModel), 0o644); err != nil {
		t.Fatal(err)
	}
	mach, err := reasonr.Build(dir, reasonr.Options{Test: true})
	if err != nil {
		t.Fatal(err)
	}
	// The memory engine appends the analytics rows of its commits.
	eng := memory.New(mach, memory.Options{})
	k := eng.Kernel()
	cat := catalog{mach.Schema(): mach}
	app := func(x kind.Executor, deps ports.EdgeDeps) http.Handler {
		return appapi.New(x, deps, appapi.Options{Catalog: cat}).Handler()
	}
	deps := ports.EdgeDeps{Auth: auth.Chain{"Test": auth.Test{Catalog: k}}}
	srv := httptest.NewServer(httpapi.New(k, deps,
		httpapi.Options{AllPublic: true, Handlers: map[string]func(kind.Executor, ports.EdgeDeps) http.Handler{"/app/": app, "/ui/": app}}).Handler())
	t.Cleanup(srv.Close)
	e := &env{t: t, srv: srv, ui: mach.UI()}
	admin := "Test actor=Staff:" + s1 + ", role=admin"

	var export int
	for _, n := range e.ui.Screen("Report").Nodes {
		if n.Primitive == "ExportButton" {
			export = n.ID
		}
	}
	if export == 0 {
		t.Fatal("no ExportButton node")
	}
	data := e.ok(e.do("GET", "/app/Office/Report", admin, ""))
	if st, _ := nodes(data)[strconv.Itoa(export)].(map[string]any); st["data"] != nil || st["pending"] != nil {
		t.Fatalf("the stream is read with the screen: %v", st)
	}

	for i, class := range []string{"economy", "economy", "comfort"} {
		id := "00000000-0000-0000-0000-0000000000b" + strconv.Itoa(i)
		e.ok(e.do("POST", "/api/Ride/"+id+"/Complete", admin, `{"classCode":"`+class+`","amount":"10.5"}`))
	}
	day := eng.Now().UTC().Format("2006-01-02")
	args := url.QueryEscape(`{"period":{"from":"` + day + `","to":"` + day + `"},"z":"UTC"}`)
	req, _ := http.NewRequest("GET", srv.URL+"/app/Office/Report/"+strconv.Itoa(export)+"?format=csv&args="+args, nil)
	req.Header.Set("Authorization", admin)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body strings.Builder
	_, _ = io.Copy(&body, resp.Body)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Disposition") != `attachment; filename="Export.csv"` {
		t.Fatalf("download: %d %v %s", resp.StatusCode, resp.Header, body.String())
	}
	if got, want := body.String(), "day,classCode,rides,fares\n"+day+",economy,2,21\n"+day+",comfort,1,10.5\n"; got != want {
		t.Fatalf("csv = %q", got)
	}

	bad := e.do("GET", "/app/Office/Report/"+strconv.Itoa(export)+"?format=pdf&args="+args, admin, "")
	if bad.status != http.StatusBadRequest {
		t.Fatalf("an unknown format: %d %s", bad.status, bad.raw)
	}
}
