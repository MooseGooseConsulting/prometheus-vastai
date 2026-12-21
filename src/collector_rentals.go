package main

import (
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Who rents the account's machines, what they earned, and whether the owner's own instance
// is up.
//
//   - Contracts are the machine's current rentals, one per renter. The owner's own instance
//     is never a renter: it is flagged own="true" when it shows up here, and it has no price
//     or earnings series, because renting from yourself costs nothing.
//   - Earnings are realized, per UTC day and component, from the earnings endpoint. They are
//     revisable, so read them as levels and never sum samples over time.
//   - Every figure comes with the result and age of the read behind it, so a failed or
//     partial read is visible instead of looking like "no renters" or "no earnings".
//
// The snapshots are emitted as constant metrics, so an ended contract disappears with the
// next successful read and a scrape never sees a half-updated set.

type rentalReadStatus struct {
	ok          bool      // the last attempt worked
	lastSuccess time.Time // zero until one has
}

type contractsSnapshot struct {
	contracts *VastAiContracts
	status    rentalReadStatus
}

type earningsSnapshot struct {
	earnings *VastAiEarnings
	status   rentalReadStatus
}

type VastAiRentalCollector struct {
	now func() time.Time

	mu         sync.Mutex
	machines   []int // machine ids, in the order Vast lists them
	contracts  map[int]*contractsSnapshot
	earnings   map[int]*earningsSnapshot
	ownIds     map[int]map[flexId]bool // the account's own instance ids, by machine
	ownRunning map[int]bool

	contract_info                       *prometheus.Desc
	contract_gpu_count                  *prometheus.Desc
	contract_price_per_gpu_dollars      *prometheus.Desc
	contract_estimated_earnings_dollars *prometheus.Desc
	contract_start_timestamp            *prometheus.Desc
	contract_end_timestamp              *prometheus.Desc
	contract_auto_renew                 *prometheus.Desc

	machine_renter_contracts_running *prometheus.Desc
	machine_renter_gpus_running      *prometheus.Desc
	machine_contracts_complete       *prometheus.Desc
	machine_contracts_omitted        *prometheus.Desc
	machine_own_instance_running     *prometheus.Desc

	earnings_completed_day_dollars *prometheus.Desc
	earnings_completed_day_start   *prometheus.Desc
	earnings_today_partial_dollars *prometheus.Desc
	earnings_last_7_days_dollars   *prometheus.Desc
	rental_read_success            *prometheus.Desc
	rental_read_last_success_time  *prometheus.Desc
}

func newVastAiRentalCollector() *VastAiRentalCollector {
	desc := func(name, help string, labels ...string) *prometheus.Desc {
		return prometheus.NewDesc("vastai_"+name, help, labels, nil)
	}
	contractLabels := []string{"machine_id", "contract_id"}

	return &VastAiRentalCollector{
		now:        time.Now,
		contracts:  make(map[int]*contractsSnapshot),
		earnings:   make(map[int]*earningsSnapshot),
		ownIds:     make(map[int]map[flexId]bool),
		ownRunning: make(map[int]bool),

		contract_info: desc("contract_info",
			"Constant 1 for each current contract on the machine (rental_type, state). own=\"true\" marks the account's own instance, which is not a renter",
			"machine_id", "contract_id", "rental_type", "state", "own"),
		contract_gpu_count: desc("contract_gpu_count", "Number of GPUs the contract holds", contractLabels...),
		contract_price_per_gpu_dollars: desc("contract_price_per_gpu_dollars",
			"What the host is paid per GPU/hour under the contract (renters only)", contractLabels...),
		contract_estimated_earnings_dollars: desc("contract_estimated_earnings_per_day_dollars",
			"Vast's estimate of the contract's earnings per day (an estimate, not realized earnings; renters only)", contractLabels...),
		contract_start_timestamp: desc("contract_start_timestamp", "Unix timestamp when the contract started", contractLabels...),
		contract_end_timestamp:   desc("contract_end_timestamp", "Unix timestamp when the contract ends", contractLabels...),
		contract_auto_renew:      desc("contract_auto_renew", "Does the contract renew by itself (1) or not (0)", contractLabels...),

		machine_renter_contracts_running: desc("machine_renter_contracts_running",
			"Running contracts on the machine, not counting the account's own instance", "machine_id"),
		machine_renter_gpus_running: desc("machine_renter_gpus_running",
			"GPUs held by running contracts on the machine, not counting the account's own instance", "machine_id"),
		machine_contracts_complete: desc("machine_contracts_complete",
			"Is the contract list whole (1), or truncated, missing contracts or degraded (0)? Renter counts are a lower bound at 0", "machine_id"),
		machine_contracts_omitted: desc("machine_contracts_omitted", "Contracts Vast left out of the list", "machine_id"),
		machine_own_instance_running: desc("machine_own_instance_running",
			"Is the account's own instance on the machine running (1), or pushed off or absent (0)? It costs nothing and has no price series", "machine_id"),

		earnings_completed_day_dollars: desc("earnings_completed_day_dollars",
			"Realized earnings of the most recent completed UTC day, by component (gpu, storage, bandwidth_up, bandwidth_down, sla). Revisable: a level, never sum samples over time",
			"machine_id", "component"),
		earnings_completed_day_start: desc("earnings_completed_day_start_timestamp",
			"Unix timestamp when the UTC day of vastai_earnings_completed_day_dollars started", "machine_id"),
		earnings_today_partial_dollars: desc("earnings_today_partial_dollars",
			"PARTIAL: realized earnings so far today (UTC), by component. Grows through the day; absent once the read is from an earlier day",
			"machine_id", "component"),
		earnings_last_7_days_dollars: desc("earnings_last_7_completed_days_dollars",
			"Realized earnings of the 7 completed UTC days before the day of the read, all components", "machine_id"),
		rental_read_success: desc("rental_read_success",
			"Did the last read of this endpoint (contracts, earnings) work (1) or fail (0)? Figures from a failed read are the last good ones",
			"machine_id", "endpoint"),
		rental_read_last_success_time: desc("rental_read_last_success_timestamp",
			"Unix timestamp of the last good read of this endpoint", "machine_id", "endpoint"),
	}
}

func (e *VastAiRentalCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{
		e.contract_info, e.contract_gpu_count, e.contract_price_per_gpu_dollars,
		e.contract_estimated_earnings_dollars, e.contract_start_timestamp, e.contract_end_timestamp,
		e.contract_auto_renew, e.machine_renter_contracts_running, e.machine_renter_gpus_running,
		e.machine_contracts_complete, e.machine_contracts_omitted, e.machine_own_instance_running,
		e.earnings_completed_day_dollars, e.earnings_completed_day_start,
		e.earnings_today_partial_dollars, e.earnings_last_7_days_dollars,
		e.rental_read_success, e.rental_read_last_success_time,
	} {
		ch <- d
	}
}

func (e *VastAiRentalCollector) UpdateFrom(info VastAiApiResults) {
	if info.myMachines == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	now := e.now()
	e.machines = e.machines[:0]
	isMine := make(map[int]bool)
	for _, machine := range *info.myMachines {
		e.machines = append(e.machines, machine.Id)
		isMine[machine.Id] = true
	}
	for id := range e.contracts {
		if !isMine[id] {
			delete(e.contracts, id)
			delete(e.earnings, id)
			delete(e.ownIds, id)
			delete(e.ownRunning, id)
		}
	}

	// The account's own instances: every instance of the account on one of its machines.
	if info.myInstances != nil {
		e.ownIds = make(map[int]map[flexId]bool)
		e.ownRunning = make(map[int]bool)
		for id := range isMine {
			e.ownRunning[id] = false
		}
		for _, instance := range *info.myInstances {
			if !isMine[instance.MachineId] {
				continue
			}
			if e.ownIds[instance.MachineId] == nil {
				e.ownIds[instance.MachineId] = make(map[flexId]bool)
			}
			e.ownIds[instance.MachineId][flexId(strconv.Itoa(instance.Id))] = true
			if instance.ActualStatus == "running" {
				e.ownRunning[instance.MachineId] = true
			}
		}
	}

	if info.contracts != nil {
		for _, id := range e.machines {
			snap := e.contracts[id]
			if snap == nil {
				snap = &contractsSnapshot{}
				e.contracts[id] = snap
			}
			if contracts := info.contracts[id]; contracts != nil {
				snap.contracts = contracts
				snap.status = rentalReadStatus{ok: true, lastSuccess: now}
			} else {
				snap.status.ok = false
			}
		}
	}

	// A nil map means no read was due; a machine missing from a non-nil one failed.
	if info.earnings != nil {
		for _, id := range e.machines {
			snap := e.earnings[id]
			if snap == nil {
				snap = &earningsSnapshot{}
				e.earnings[id] = snap
			}
			if earnings := info.earnings[id]; earnings != nil {
				snap.earnings = earnings
				snap.status = rentalReadStatus{ok: true, lastSuccess: now}
			} else {
				snap.status.ok = false
			}
		}
	}
}

func (e *VastAiRentalCollector) Collect(ch chan<- prometheus.Metric) {
	e.mu.Lock()
	defer e.mu.Unlock()

	gauge := func(d *prometheus.Desc, v float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, labels...)
	}
	unixOrZero := func(t time.Time) float64 {
		if t.IsZero() {
			return 0
		}
		return float64(t.Unix())
	}
	today := e.now().Unix() / secondsPerDay

	for _, id := range e.machines {
		machineId := strconv.Itoa(id)

		if running, ok := e.ownRunning[id]; ok {
			gauge(e.machine_own_instance_running, boolToFloat(running), machineId)
		}

		if snap := e.contracts[id]; snap != nil {
			gauge(e.rental_read_success, boolToFloat(snap.status.ok), machineId, "contracts")
			gauge(e.rental_read_last_success_time, unixOrZero(snap.status.lastSuccess), machineId, "contracts")
			if snap.contracts != nil {
				e.collectContracts(ch, machineId, snap.contracts, e.ownIds[id])
			}
		}

		if snap := e.earnings[id]; snap != nil {
			gauge(e.rental_read_success, boolToFloat(snap.status.ok), machineId, "earnings")
			gauge(e.rental_read_last_success_time, unixOrZero(snap.status.lastSuccess), machineId, "earnings")
			if snap.earnings != nil {
				e.collectEarnings(ch, machineId, snap.earnings, today)
			}
		}
	}
}

func (e *VastAiRentalCollector) collectContracts(ch chan<- prometheus.Metric, machineId string, c *VastAiContracts, own map[flexId]bool) {
	gauge := func(d *prometheus.Desc, v float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, labels...)
	}

	rentersRunning := 0
	gpusRunning := 0.0
	for _, row := range c.Contracts {
		id := string(row.ContractId)
		isOwn := own[row.ContractId]
		gauge(e.contract_info, 1, machineId, id, row.RentalType, row.State, strconv.FormatBool(isOwn))
		gauge(e.contract_gpu_count, row.NumGpus, machineId, id)
		if row.StartDate != nil {
			gauge(e.contract_start_timestamp, *row.StartDate, machineId, id)
		}
		if row.EndDate != nil {
			gauge(e.contract_end_timestamp, *row.EndDate, machineId, id)
		}
		if isOwn {
			continue
		}
		gauge(e.contract_auto_renew, boolToFloat(row.AutoRenew), machineId, id)
		if row.GpuPriceDph != nil {
			gauge(e.contract_price_per_gpu_dollars, *row.GpuPriceDph, machineId, id)
		}
		if row.EarnDay != nil {
			gauge(e.contract_estimated_earnings_dollars, *row.EarnDay, machineId, id)
		}
		if row.State == "running" {
			rentersRunning++
			gpusRunning += row.NumGpus
		}
	}
	gauge(e.machine_renter_contracts_running, float64(rentersRunning), machineId)
	gauge(e.machine_renter_gpus_running, gpusRunning, machineId)
	gauge(e.machine_contracts_complete, boolToFloat(c.Complete), machineId)
	gauge(e.machine_contracts_omitted, float64(c.Omitted), machineId)
}

func (e *VastAiRentalCollector) collectEarnings(ch chan<- prometheus.Metric, machineId string, r *VastAiEarnings, today int64) {
	gauge := func(d *prometheus.Desc, v float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, labels...)
	}

	// The days are relative to the day of the read, so a cached answer still says which day it
	// covers. Today's partial is dropped once the UTC day has moved on.
	completed := r.FetchDay - 1
	for i, name := range earningsComponentNames {
		gauge(e.earnings_completed_day_dollars, r.Days[completed][i], machineId, name)
	}
	gauge(e.earnings_completed_day_start, float64(completed*secondsPerDay), machineId)

	if r.FetchDay == today {
		for i, name := range earningsComponentNames {
			gauge(e.earnings_today_partial_dollars, r.Days[today][i], machineId, name)
		}
	}

	last7 := 0.0
	for day := r.FetchDay - 7; day < r.FetchDay; day++ {
		last7 += r.Days[day].total()
	}
	gauge(e.earnings_last_7_days_dollars, last7, machineId)
}
