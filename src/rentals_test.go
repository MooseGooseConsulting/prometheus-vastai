package main

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

const testKey = "test-secret-key-do-not-leak"

// Points the API client at srv for the length of a test.
func useTestApi(t *testing.T, srv *httptest.Server) {
	t.Helper()
	oldBase, oldKey, oldInterval := apiBase, apiKey, queryInterval
	key := testKey
	apiBase, apiKey, queryInterval = srv.URL, &key, 0
	t.Cleanup(func() { apiBase, apiKey, queryInterval = oldBase, oldKey, oldInterval })
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(io.Discard) })
	return &buf
}

type sample struct {
	labels map[string]string
	value  float64
}

// collect gathers a collector's metrics, by metric name.
func collect(t *testing.T, c prometheus.Collector) map[string][]sample {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string][]sample)
	for _, f := range families {
		for _, m := range f.GetMetric() {
			s := sample{labels: map[string]string{}}
			for _, l := range m.GetLabel() {
				s.labels[l.GetName()] = l.GetValue()
			}
			s.value = m.GetGauge().GetValue()
			out[f.GetName()] = append(out[f.GetName()], s)
		}
	}
	_ = dto.MetricType_GAUGE
	return out
}

func find(samples []sample, want map[string]string) *sample {
	for i, s := range samples {
		match := true
		for k, v := range want {
			if s.labels[k] != v {
				match = false
			}
		}
		if match {
			return &samples[i]
		}
	}
	return nil
}

func TestParseContractsDedupesAndIsComplete(t *testing.T) {
	body := `{"contracts":[
		{"contract_id":67052406,"rental_type":" on-demand ","state":"running","num_gpus":4,"gpu_price_dph":1.24,"earn_day":118.9,"start_date":1.7e9,"end_date":1.8e9,"auto_renew":false},
		{"contract_id":"67052406","rental_type":"on-demand","state":"stopped","num_gpus":1},
		{"contract_id":"7","state":"running","num_gpus":2}
	],"truncated":false,"omitted_count":0,"omitted_contract_ids":[],"billing_degraded":false,"aggregation_degraded":false}`
	got, err := parseContracts([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Contracts) != 2 {
		t.Fatalf("want 2 contracts after dedupe, got %d", len(got.Contracts))
	}
	if first := got.Contracts[0]; first.State != "running" || first.RentalType != "on-demand" || first.NumGpus != 4 {
		t.Fatalf("the first row of a repeated contract_id must win, and strings be trimmed: %+v", first)
	}
	if !got.Complete {
		t.Fatal("a whole list must be complete")
	}
}

func TestParseContractsCompleteness(t *testing.T) {
	for name, extra := range map[string]string{
		"truncated":   `"truncated":true`,
		"omitted":     `"omitted_count":2`,
		"omitted ids": `"omitted_contract_ids":[5]`,
		"billing":     `"billing_degraded":true`,
		"aggregation": `"aggregation_degraded":true`,
	} {
		got, err := parseContracts([]byte(`{"contracts":[],` + extra + `}`))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got.Complete {
			t.Errorf("%s: partial data must not be reported complete", name)
		}
	}
	got, err := parseContracts([]byte(`{"contracts":null,"omitted_count":null,"omitted_contract_ids":null}`))
	if err != nil || !got.Complete || len(got.Contracts) != 0 {
		t.Fatalf("null fields are an empty, complete list: %+v %v", got, err)
	}
}

func TestParseContractsRejectsBadAnswers(t *testing.T) {
	for name, body := range map[string]string{
		"error envelope": `{"success":false,"error":"nope"}`,
		"error text":     `{"error":"nope","contracts":[]}`,
		"no list":        `{"truncated":false}`,
		"not json":       `<html>`,
		"no id":          `{"contracts":[{"state":"running"}]}`,
	} {
		if _, err := parseContracts([]byte(body)); err == nil {
			t.Errorf("%s: want an error, not an empty list of renters", name)
		}
	}
}

func TestParseEarningsKeepsOnlyNumbers(t *testing.T) {
	body := []byte(`{"success":true,"fullname":"Jane Q Public","email":"jane@example.com","address":"1 Main St","taxinfo":"123-45-6789",
		"per_day":[
		{"day":20440,"gpu_earn":120.44,"sto_earn":0.5,"bwu_earn":null,"bwd_earn":0.1,"sla_earn":0},
		{"day":20441,"gpu_earn":98.43},
		{"day":19000,"gpu_earn":999}
	]}`)
	got, err := parseEarnings(body, 20442, 20435)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Days) != 2 {
		t.Fatalf("days outside the window must be dropped: %v", got.Days)
	}
	if d := got.Days[20440]; d[earnGpu] != 120.44 || d[earnStorage] != 0.5 || d[earnBandwidthUp] != 0 || d[earnBandwidthDown] != 0.1 {
		t.Fatalf("components: %v", d)
	}
	if strings.Contains(string(body), "Jane") || strings.Contains(string(body), "example.com") {
		t.Fatal("the body must be wiped after parsing")
	}
}

func TestParseEarningsErrorsCarryNoBody(t *testing.T) {
	for name, body := range map[string]string{
		"error":     `{"success":false,"error":"jane@example.com","fullname":"Jane"}`,
		"bad json":  `{"fullname":"Jane","per_day":[`,
		"bad value": `{"fullname":"Jane","per_day":[{"day":20440,"gpu_earn":"jane@example.com"}]}`,
		"no days":   `{"fullname":"Jane"}`,
		"dup day":   `{"fullname":"Jane","per_day":[{"day":20440,"gpu_earn":1},{"day":20440,"gpu_earn":2}]}`,
		"half day":  `{"fullname":"Jane","per_day":[{"day":20440.5,"gpu_earn":1}]}`,
	} {
		_, err := parseEarnings([]byte(body), 20442, 20435)
		if err == nil {
			t.Errorf("%s: want an error", name)
			continue
		}
		if strings.Contains(err.Error(), "Jane") || strings.Contains(err.Error(), "example.com") {
			t.Errorf("%s: the error quotes the body: %v", name, err)
		}
	}
}

func TestEarningsGateReadsOncePerHour(t *testing.T) {
	var g earningsGate
	start := time.Unix(1_800_000_000, 0)
	if !g.take(start) {
		t.Fatal("the first read is due")
	}
	if g.take(start.Add(59 * time.Minute)) {
		t.Fatal("not due again within the hour, even though the last read may have failed")
	}
	if !g.take(start.Add(time.Hour)) {
		t.Fatal("due after the hour")
	}
}

func TestApiSendsKeyAsHeaderOnlyAndKeepsItOutOfErrors(t *testing.T) {
	var gotAuth, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotQuery = r.Header.Get("Authorization"), r.URL.RawQuery
		_, _ = w.Write([]byte(`{}`))
	}))
	useTestApi(t, srv)
	logs := captureLog(t)

	if _, err := vastApiGet("machines", "machines", nil, time.Second, true); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer "+testKey {
		t.Errorf("Authorization header: %q", gotAuth)
	}
	if strings.Contains(gotQuery, "api_key") || strings.Contains(gotQuery, testKey) {
		t.Errorf("the key must not be in the URL: %q", gotQuery)
	}

	srv.Close() // a network error quotes the URL in net/http's error
	_, err := vastApiGet("machines", "machines", nil, time.Second, true)
	if err == nil {
		t.Fatal("want a connection error")
	}
	if strings.Contains(err.Error(), testKey) || strings.Contains(logs.String(), testKey) {
		t.Errorf("the key leaked: %v", err)
	}
	if strings.Contains(err.Error(), "http://") {
		t.Errorf("the error must not quote the URL: %v", err)
	}
}

func TestApiRefusesRedirectsSoTheKeyStaysPut(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusFound)
	}))
	defer srv.Close()
	useTestApi(t, srv)
	captureLog(t)

	if _, err := vastApiGet("machines", "machines", nil, time.Second, true); err == nil {
		t.Fatal("a redirect is a failed read")
	}
	if hits.Load() != 0 {
		t.Fatal("the redirect target was contacted")
	}
}

func TestSensitiveEndpointsNeverLogTheirBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"fullname":"Jane Q Public","email":"jane@example.com"}`))
	}))
	defer srv.Close()
	useTestApi(t, srv)
	logs := captureLog(t)

	if _, err := getMachineEarnings(1, time.Now()); err == nil {
		t.Fatal("want an error")
	}
	if _, err := getMachineContracts(1); err == nil {
		t.Fatal("want an error")
	}
	if strings.Contains(logs.String(), "Jane") || strings.Contains(logs.String(), "example.com") {
		t.Fatalf("a response body reached the log: %s", logs.String())
	}
}

func rentalFixture(now time.Time) (*VastAiRentalCollector, VastAiApiResults) {
	c := newVastAiRentalCollector()
	c.now = func() time.Time { return now }
	machines := []VastAiMachine{{Id: 155068}}
	instances := []VastAiInstance{{Id: 61149337, MachineId: 155068, ActualStatus: "running", IsBid: true}}
	today := now.Unix() / secondsPerDay
	info := VastAiApiResults{
		myMachines:  &machines,
		myInstances: &instances,
		contracts: map[int]*VastAiContracts{155068: {
			Complete: true,
			Contracts: []VastAiContract{
				{ContractId: "67052406", RentalType: "on-demand", State: "running", NumGpus: 4, GpuPriceDph: ptr(1.24), EarnDay: ptr(118.0), AutoRenew: true},
				{ContractId: "61149337", RentalType: "bid", State: "running", NumGpus: 4, GpuPriceDph: ptr(0.3), EarnDay: ptr(9.0)},
			},
		}},
		earnings: map[int]*VastAiEarnings{155068: {FetchDay: today, Days: map[int64]earningsDay{
			today:     {earnGpu: 0.53},
			today - 1: {earnGpu: 0.53, earnStorage: 0.01},
			today - 2: {earnGpu: 98.43},
			today - 3: {earnGpu: 120.44},
		}}},
	}
	return c, info
}

func ptr(v float64) *float64 { return &v }

func TestRentalMetrics(t *testing.T) {
	now := time.Unix(1_800_000_000+3600, 0)
	c, info := rentalFixture(now)
	c.UpdateFrom(info)
	m := collect(t, c)
	machine := map[string]string{"machine_id": "155068"}

	if s := find(m["vastai_machine_renter_contracts_running"], machine); s == nil || s.value != 1 {
		t.Errorf("one renter, the own instance not counted: %+v", m["vastai_machine_renter_contracts_running"])
	}
	if s := find(m["vastai_machine_renter_gpus_running"], machine); s == nil || s.value != 4 {
		t.Errorf("renter gpus: %+v", m["vastai_machine_renter_gpus_running"])
	}
	if s := find(m["vastai_machine_contracts_complete"], machine); s == nil || s.value != 1 {
		t.Errorf("complete: %+v", m["vastai_machine_contracts_complete"])
	}
	if s := find(m["vastai_contract_info"], map[string]string{"contract_id": "61149337"}); s == nil || s.labels["own"] != "true" {
		t.Errorf("the own instance must be flagged: %+v", m["vastai_contract_info"])
	}
	if s := find(m["vastai_contract_info"], map[string]string{"contract_id": "67052406"}); s == nil || s.labels["own"] != "false" {
		t.Errorf("the renter must not be flagged own: %+v", m["vastai_contract_info"])
	}
	// No price, estimate or renewal series for the own instance.
	for _, name := range []string{"vastai_contract_price_per_gpu_dollars", "vastai_contract_estimated_earnings_per_day_dollars", "vastai_contract_auto_renew"} {
		if find(m[name], map[string]string{"contract_id": "61149337"}) != nil {
			t.Errorf("%s exists for the own instance", name)
		}
		if find(m[name], map[string]string{"contract_id": "67052406"}) == nil {
			t.Errorf("%s missing for the renter", name)
		}
	}
	if s := find(m["vastai_machine_own_instance_running"], machine); s == nil || s.value != 1 {
		t.Errorf("own instance up: %+v", m["vastai_machine_own_instance_running"])
	}

	// Earnings: today is partial, yesterday completed, the 7 completed days summed.
	if s := find(m["vastai_earnings_completed_day_dollars"], map[string]string{"component": "gpu"}); s == nil || s.value != 0.53 {
		t.Errorf("completed day: %+v", m["vastai_earnings_completed_day_dollars"])
	}
	if s := find(m["vastai_earnings_today_partial_dollars"], map[string]string{"component": "gpu"}); s == nil || s.value != 0.53 {
		t.Errorf("today partial: %+v", m["vastai_earnings_today_partial_dollars"])
	}
	want := 0.53 + 0.01 + 98.43 + 120.44
	if s := find(m["vastai_earnings_last_7_completed_days_dollars"], machine); s == nil || s.value < want-1e-9 || s.value > want+1e-9 {
		t.Errorf("last 7: %+v want %v", m["vastai_earnings_last_7_completed_days_dollars"], want)
	}
	for _, name := range []string{"vastai_rental_read_success", "vastai_rental_read_last_success_timestamp"} {
		if len(m[name]) != 2 {
			t.Errorf("%s: want contracts and earnings, got %+v", name, m[name])
		}
	}
}

func TestOwnInstancePushedOffReadsZero(t *testing.T) {
	c, info := rentalFixture(time.Unix(1_800_000_000, 0))
	(*info.myInstances)[0].ActualStatus = "exited"
	c.UpdateFrom(info)
	m := collect(t, c)
	if s := find(m["vastai_machine_own_instance_running"], nil); s == nil || s.value != 0 {
		t.Errorf("a pushed-off own instance reads 0: %+v", m["vastai_machine_own_instance_running"])
	}
	// And gone from the list altogether.
	empty := []VastAiInstance{}
	info.myInstances = &empty
	c.UpdateFrom(info)
	m = collect(t, c)
	if s := find(m["vastai_machine_own_instance_running"], nil); s == nil || s.value != 0 {
		t.Errorf("an absent own instance reads 0: %+v", m["vastai_machine_own_instance_running"])
	}
}

func TestPartialContractsAreVisibleAndFailedReadsKeepLastGood(t *testing.T) {
	c, info := rentalFixture(time.Unix(1_800_000_000, 0))
	info.contracts[155068].Complete = false
	info.contracts[155068].Omitted = 3
	c.UpdateFrom(info)
	m := collect(t, c)
	if s := find(m["vastai_machine_contracts_complete"], nil); s == nil || s.value != 0 {
		t.Errorf("partial data must say so: %+v", m["vastai_machine_contracts_complete"])
	}
	if s := find(m["vastai_machine_contracts_omitted"], nil); s == nil || s.value != 3 {
		t.Errorf("omitted: %+v", m["vastai_machine_contracts_omitted"])
	}

	// Next cycle: the contracts read failed (machine absent) and no earnings read was due.
	info.contracts = map[int]*VastAiContracts{}
	info.earnings = nil
	c.UpdateFrom(info)
	m = collect(t, c)
	if s := find(m["vastai_rental_read_success"], map[string]string{"endpoint": "contracts"}); s == nil || s.value != 0 {
		t.Errorf("a failed read must show: %+v", m["vastai_rental_read_success"])
	}
	if s := find(m["vastai_rental_read_success"], map[string]string{"endpoint": "earnings"}); s == nil || s.value != 1 {
		t.Errorf("earnings were not read, and the last read worked: %+v", m["vastai_rental_read_success"])
	}
	if len(m["vastai_contract_info"]) != 2 {
		t.Errorf("the last good contracts are kept: %+v", m["vastai_contract_info"])
	}
}

func TestEndedContractDisappears(t *testing.T) {
	c, info := rentalFixture(time.Unix(1_800_000_000, 0))
	c.UpdateFrom(info)
	info.contracts[155068] = &VastAiContracts{Complete: true}
	c.UpdateFrom(info)
	m := collect(t, c)
	if len(m["vastai_contract_info"]) != 0 {
		t.Errorf("an ended contract must drop out: %+v", m["vastai_contract_info"])
	}
	if s := find(m["vastai_machine_renter_contracts_running"], nil); s == nil || s.value != 0 {
		t.Errorf("no renters: %+v", m["vastai_machine_renter_contracts_running"])
	}
}

func TestTodayPartialDroppedOnceTheDayMovesOn(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	c, info := rentalFixture(now)
	c.UpdateFrom(info)
	c.now = func() time.Time { return now.Add(26 * time.Hour) }
	m := collect(t, c)
	if len(m["vastai_earnings_today_partial_dollars"]) != 0 {
		t.Errorf("a stale partial must go: %+v", m["vastai_earnings_today_partial_dollars"])
	}
	if len(m["vastai_earnings_completed_day_dollars"]) == 0 {
		t.Error("the completed day stays, with its start timestamp saying which day it is")
	}
}

func TestOwnInstancePricesOffByDefault(t *testing.T) {
	machines := []VastAiMachine{{Id: 155068, Hostname: "h", GpuName: "RTX 3090", NumGpus: 4}}
	bundle := 5
	instances := []VastAiInstance{
		{Id: 61149337, MachineId: 155068, ActualStatus: "running", DphBase: 0.3, MinBid: 0.2, NumGpus: 4},
		{Id: 7, MachineId: 155068, ActualStatus: "running", DphBase: 1.2, BundleId: &bundle, NumGpus: 1},
	}
	info := VastAiApiResults{myMachines: &machines, myInstances: &instances}
	snap := &OfferCacheSnapshot{}

	for _, enabled := range []bool{false, true} {
		old := *ownInstancePrices
		*ownInstancePrices = enabled
		c := newVastAiAccountCollector()
		c.UpdateMachinesAndInstances(info, snap)
		m := collect(t, c)
		*ownInstancePrices = old

		hasPrice := len(m["vastai_instance_my_bid_per_gpu_dollars"]) > 0 || len(m["vastai_instance_min_bid_per_gpu_dollars"]) > 0
		if hasPrice != enabled {
			t.Errorf("own-instance-prices=%v but price series present=%v", enabled, hasPrice)
		}
		if len(m["vastai_instance_is_running"]) != 2 {
			t.Errorf("the status is always exported: %+v", m["vastai_instance_is_running"])
		}
	}
}

func TestGetRentalInfoReadsContractsAndEarningsOnceAnHour(t *testing.T) {
	var contractCalls, earningCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v0/machines/155068/contracts/":
			contractCalls.Add(1)
			_, _ = w.Write([]byte(`{"contracts":[{"contract_id":1,"state":"running","num_gpus":2}],"truncated":false}`))
		case "/api/v0/users/me/machine-earnings/":
			earningCalls.Add(1)
			q := r.URL.Query()
			if q.Get("machid") != "155068" || q.Get("owner") != "me" || q.Get("sday") == "" || q.Get("eday") == "" {
				t.Errorf("earnings query: %v", q)
			}
			_, _ = w.Write([]byte(`{"email":"x@example.com","per_day":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	useTestApi(t, srv)
	captureLog(t)
	earningsPolling = earningsGate{}

	machines := []VastAiMachine{{Id: 155068}}
	var first, second VastAiApiResults
	first.myMachines, second.myMachines = &machines, &machines
	getRentalInfo(&first)
	getRentalInfo(&second)

	if len(first.contracts) != 1 || len(first.earnings) != 1 {
		t.Fatalf("first cycle: %+v", first)
	}
	if second.earnings != nil || len(second.contracts) != 1 {
		t.Fatalf("second cycle reads contracts again but earnings not yet: %+v", second)
	}
	if contractCalls.Load() != 2 || earningCalls.Load() != 1 {
		t.Fatalf("calls: contracts=%d earnings=%d", contractCalls.Load(), earningCalls.Load())
	}
}

func TestNoOffersReadsOnlyTheAccountEndpoints(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/api/v0/machines/":
			_, _ = w.Write([]byte(`{"machines":[{"id":155068,"hostname":"h","gpu_name":"RTX 3090","num_gpus":4}]}`))
		case "/api/v1/instances/":
			_, _ = w.Write([]byte(`{"instances":[{"id":61149337,"machine_id":155068,"actual_status":"running"}]}`))
		case "/api/v0/users/current/invoices/":
			_, _ = w.Write([]byte(`{"current":{"charges":0},"invoices":[]}`))
		case "/api/v0/invoices/":
			_, _ = w.Write([]byte(`[]`))
		case "/api/v0/machines/155068/contracts/":
			_, _ = w.Write([]byte(`{"contracts":[]}`))
		case "/api/v0/users/me/machine-earnings/":
			_, _ = w.Write([]byte(`{"per_day":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	useTestApi(t, srv)
	captureLog(t)
	earningsPolling = earningsGate{}

	oldNoOffers, oldState := *noOffers, *stateDir
	*noOffers, *stateDir = true, t.TempDir()
	t.Cleanup(func() { *noOffers, *stateDir = oldNoOffers, oldState })

	info := getVastAiInfo("")
	if info.myMachines == nil || info.myInstances == nil || info.payouts == nil || info.contracts == nil || info.earnings == nil {
		t.Fatalf("every account read should have worked: %+v", info)
	}
	for _, p := range paths {
		if strings.Contains(p, "bundles") {
			t.Fatalf("the marketplace was read: %v", paths)
		}
	}
}
