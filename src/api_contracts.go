package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	jsonv2 "github.com/go-json-experiment/json"
	"github.com/go-json-experiment/json/jsontext"
)

// flexId reads an id that Vast sends as either a JSON number or a string.
type flexId string

func (id *flexId) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*id = flexId(strings.TrimSpace(s))
		return nil
	}
	if string(b) == "null" {
		*id = ""
		return nil
	}
	if _, err := strconv.ParseFloat(string(b), 64); err != nil {
		return fmt.Errorf("invalid id %q", b)
	}
	*id = flexId(b)
	return nil
}

// One row of GET /api/v0/machines/{id}/contracts/: a rental that currently holds GPUs of the
// machine. Only the fields the exporter reads are declared.
type VastAiContract struct {
	ContractId  flexId   `json:"contract_id"`
	RentalType  string   `json:"rental_type"`
	State       string   `json:"state"`
	StartDate   *float64 `json:"start_date"` // unix timestamp
	EndDate     *float64 `json:"end_date"`   // unix timestamp
	NumGpus     float64  `json:"num_gpus"`
	GpuPriceDph *float64 `json:"gpu_price_dph"` // what the host is paid per GPU hour
	EarnDay     *float64 `json:"earn_day"`      // Vast's estimate, not realized earnings
	AutoRenew   bool     `json:"auto_renew"`
}

type VastAiContracts struct {
	Contracts []VastAiContract // one per contract_id
	// False when Vast says the list is cut short or estimated around: truncated, omitted
	// contracts, or degraded billing or aggregation. The rows are then a lower bound.
	Complete bool
	Omitted  int
}

type contractsEnvelope struct {
	Success             *bool          `json:"success"`
	Error               jsontext.Value `json:"error"`
	Contracts           jsontext.Value `json:"contracts"`
	Truncated           bool           `json:"truncated"`
	OmittedCount        *float64       `json:"omitted_count"`
	OmittedContractIds  jsontext.Value `json:"omitted_contract_ids"`
	BillingDegraded     bool           `json:"billing_degraded"`
	AggregationDegraded bool           `json:"aggregation_degraded"`
}

func isEmptyJson(v jsontext.Value) bool {
	s := strings.TrimSpace(string(v))
	return s == "" || s == "null" || s == "[]" || s == "{}" || s == `""` || s == "false"
}

// parseContracts reads the contracts envelope. An error envelope or a body without a
// contracts list is an error, never "no contracts".
func parseContracts(body []byte) (*VastAiContracts, error) {
	var env contractsEnvelope
	if err := jsonv2.Unmarshal(body, &env, jsontext.AllowDuplicateNames(true)); err != nil {
		return nil, errors.New("invalid contracts response")
	}
	if (env.Success != nil && !*env.Success) || !isEmptyJson(env.Error) {
		return nil, errors.New("Vast reported an error for the contracts")
	}
	if len(env.Contracts) == 0 {
		return nil, errors.New("contracts response has no contracts list")
	}
	var rows []VastAiContract
	if strings.TrimSpace(string(env.Contracts)) != "null" {
		if err := jsonv2.Unmarshal(env.Contracts, &rows, jsontext.AllowDuplicateNames(true)); err != nil {
			return nil, errors.New("invalid contracts list")
		}
	}

	result := &VastAiContracts{}
	seen := make(map[flexId]bool)
	for _, row := range rows {
		if row.ContractId == "" {
			return nil, errors.New("contract without an id")
		}
		// The same contract can appear more than once; the first row is the one kept.
		if seen[row.ContractId] {
			continue
		}
		seen[row.ContractId] = true
		row.RentalType = strings.TrimSpace(row.RentalType)
		row.State = strings.TrimSpace(row.State)
		result.Contracts = append(result.Contracts, row)
	}

	if env.OmittedCount != nil {
		result.Omitted = int(*env.OmittedCount)
	}
	result.Complete = !env.Truncated &&
		(env.OmittedCount == nil || *env.OmittedCount == 0) &&
		isEmptyJson(env.OmittedContractIds) &&
		!env.BillingDegraded &&
		!env.AggregationDegraded
	return result, nil
}

func getMachineContracts(machineId int) (*VastAiContracts, error) {
	body, err := vastApiGet("machines/"+strconv.Itoa(machineId)+"/contracts", "machines/contracts", nil, defaultTimeout, false)
	if err != nil {
		return nil, err
	}
	contracts, err := parseContracts(body)
	if err != nil {
		// No body in the log: a contract can name its renter.
		return nil, err
	}
	return contracts, nil
}
