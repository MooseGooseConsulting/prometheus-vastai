package main

import (
	"errors"
	"log"
	"math"
	"net/url"
	"strconv"
	"sync"
	"time"

	jsonv2 "github.com/go-json-experiment/json"
	"github.com/go-json-experiment/json/jsontext"
)

// Realized earnings of a machine, per UTC day, from
// GET /api/v0/users/me/machine-earnings/?owner=me&sday=&eday=&machid=
//
// The answer also carries the account owner's name, e-mail, address and tax data. They are
// never declared here, so the decoder skips them; the body is wiped after parsing; and this
// endpoint's failures never log the response (see vastApiGet).

const (
	secondsPerDay = 24 * 60 * 60
	// The endpoint is rate limited, and earnings move slowly.
	earningsMinInterval = time.Hour
	// Today (partial) and the 7 completed UTC days before it.
	earningsWindowDays = 8
)

// The components of an earnings row, in the order of an earningsDay.
const (
	earnGpu = iota
	earnStorage
	earnBandwidthUp
	earnBandwidthDown
	earnSla
	earnComponentCount
)

var earningsComponentNames = [earnComponentCount]string{"gpu", "storage", "bandwidth_up", "bandwidth_down", "sla"}

type earningsDay [earnComponentCount]float64

func (d earningsDay) total() float64 {
	sum := 0.0
	for _, v := range d {
		sum += v
	}
	return sum
}

type VastAiEarnings struct {
	FetchDay int64 // UTC day (days since the epoch) of the read
	// A day without a row is a day with no earnings, and is absent.
	Days map[int64]earningsDay
}

type earningsRow struct {
	Day     *float64 `json:"day"`
	GpuEarn *float64 `json:"gpu_earn"`
	StoEarn *float64 `json:"sto_earn"`
	BwuEarn *float64 `json:"bwu_earn"`
	BwdEarn *float64 `json:"bwd_earn"`
	SlaEarn *float64 `json:"sla_earn"`
}

type earningsEnvelope struct {
	Success *bool          `json:"success"`
	Error   jsontext.Value `json:"error"`
	PerDay  jsontext.Value `json:"per_day"`
}

var errInvalidEarnings = errors.New("invalid earnings response")

// parseEarnings keeps only the numeric earnings of the days first..last, and wipes body. Its
// errors are fixed text: nothing from the body can reach a log line through them.
func parseEarnings(body []byte, fetchDay, first int64) (*VastAiEarnings, error) {
	defer clear(body)

	var env earningsEnvelope
	if err := jsonv2.Unmarshal(body, &env, jsontext.AllowDuplicateNames(true)); err != nil {
		return nil, errInvalidEarnings
	}
	if (env.Success != nil && !*env.Success) || !isEmptyJson(env.Error) || len(env.PerDay) == 0 {
		return nil, errInvalidEarnings
	}
	var rows []earningsRow
	if err := jsonv2.Unmarshal(env.PerDay, &rows, jsontext.AllowDuplicateNames(true)); err != nil {
		return nil, errInvalidEarnings
	}

	result := &VastAiEarnings{FetchDay: fetchDay, Days: make(map[int64]earningsDay)}
	for _, row := range rows {
		if row.Day == nil || *row.Day != math.Trunc(*row.Day) {
			return nil, errInvalidEarnings
		}
		day := int64(*row.Day)
		if day < first || day > fetchDay {
			continue
		}
		if _, dup := result.Days[day]; dup {
			// Summing or choosing between two rows would be a guess.
			return nil, errInvalidEarnings
		}
		var d earningsDay
		for i, v := range [earnComponentCount]*float64{row.GpuEarn, row.StoEarn, row.BwuEarn, row.BwdEarn, row.SlaEarn} {
			if v == nil {
				continue
			}
			if math.IsNaN(*v) || math.IsInf(*v, 0) {
				return nil, errInvalidEarnings
			}
			d[i] = *v
		}
		result.Days[day] = d
	}
	return result, nil
}

func getMachineEarnings(machineId int, now time.Time) (*VastAiEarnings, error) {
	today := now.Unix() / secondsPerDay
	first := today - (earningsWindowDays - 1)
	args := url.Values{
		"owner":  {"me"},
		"sday":   {strconv.FormatInt(first, 10)},
		"eday":   {strconv.FormatInt(today, 10)},
		"machid": {strconv.Itoa(machineId)},
	}
	body, err := vastApiGet("users/me/machine-earnings", "users/me/machine-earnings", args, defaultTimeout, false)
	if err != nil {
		return nil, err
	}
	return parseEarnings(body, today, first)
}

// Read at most once per earningsMinInterval, whether or not the read worked: a failing read
// must not turn into a request every cycle on a rate-limited endpoint.
type earningsGate struct {
	mu          sync.Mutex
	lastAttempt time.Time
}

var earningsPolling earningsGate

// take reports whether a read is due, and counts it as attempted when it is.
func (g *earningsGate) take(now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.lastAttempt.IsZero() && now.Sub(g.lastAttempt) < earningsMinInterval {
		return false
	}
	g.lastAttempt = now
	return true
}

// Contracts of every machine each cycle (an ended contract drops out of the list, so there is
// no later chance to see it), earnings when due.
func getRentalInfo(result *VastAiApiResults) {
	if testDataSource != "" {
		// Earnings carry personal data and are not recorded as test data.
		return
	}

	result.contracts = make(map[int]*VastAiContracts)
	for i, machine := range *result.myMachines {
		if i > 0 {
			time.Sleep(queryInterval)
		}
		if contracts, err := getMachineContracts(machine.Id); err != nil {
			log.Println("ERROR:", err)
		} else {
			result.contracts[machine.Id] = contracts
		}
	}

	if !earningsPolling.take(time.Now()) {
		return
	}
	result.earnings = make(map[int]*VastAiEarnings)
	for _, machine := range *result.myMachines {
		time.Sleep(queryInterval)
		if earnings, err := getMachineEarnings(machine.Id, time.Now()); err != nil {
			log.Println("ERROR:", err)
		} else {
			result.earnings[machine.Id] = earnings
		}
	}
}
