package metrics

import (
	"math"
	"sync"
	"time"
)

// CostForecaster tracks spending velocity and predicts end-of-period costs.
type CostForecaster struct {
	mu      sync.RWMutex
	samples []costSample
	maxAge  time.Duration
	window  int
}

type costSample struct {
	timestamp time.Time
	costUSD   float64
}

// AvgDaysPerMonth is the mean Gregorian month: 365.25 / 12. Projecting a
// monthly figure as rate*24*30 under-reports by 1.44% (measured: $720.00
// against $730.50 at $1/hr), every month, in the same direction — which for a
// budget projection is the direction that does not warn you. inferctl's `cost`
// command carries the same constant for the same reason; see its STATUS.md.
const AvgDaysPerMonth = 30.4375

// HoursPerDay is named so the two projections below cannot disagree.
const HoursPerDay = 24

// BudgetStatus explains DaysUntilBudget, whose zero value is otherwise three
// contradictory answers at once. Measured 2026-12-18, all three returned 0.0:
//
//	no budget configured                 DaysUntilBudget=0.0  rate=$5.000/hr
//	budget already exceeded              DaysUntilBudget=0.0  rate=$150.000/hr
//	spending nothing (infinite runway)   DaysUntilBudget=0.0  rate=$0.000/hr
//
// An alert on `days_until_budget < 1` therefore fires on a tenant with no
// budget set and on a tenant spending nothing, which are the two cases that
// most need not to page anyone. Read Status before reading DaysUntilBudget.
type BudgetStatus string

const (
	// BudgetNotConfigured means budgetUSD was <= 0: no budget to run out of.
	BudgetNotConfigured BudgetStatus = "not_configured"
	// BudgetExceeded means current spend is already at or over the budget.
	// DaysUntilBudget is 0 and that is the true answer.
	BudgetExceeded BudgetStatus = "exceeded"
	// BudgetNoSpend means the measured rate is zero, so the runway is
	// unbounded. DaysUntilBudget is 0 and that is NOT the answer.
	BudgetNoSpend BudgetStatus = "no_spend"
	// BudgetProjected is the only status under which DaysUntilBudget is a
	// projection.
	BudgetProjected BudgetStatus = "projected"
)

// ForecastResult contains the prediction and supporting data.
type ForecastResult struct {
	CurrentSpendUSD     float64
	SpendRatePerHour    float64
	ProjectedDailyUSD   float64
	ProjectedMonthlyUSD float64
	// DaysUntilBudget is meaningful only when Status == BudgetProjected.
	DaysUntilBudget float64
	Status          BudgetStatus
	Confidence      string // "high", "medium", "low"
	// SamplesUsed is how many samples the rate was computed from. It differs
	// from SampleCount() after a counter reset, because everything before the
	// reset belongs to a different counter and is discarded.
	SamplesUsed int
}

// NewCostForecaster creates a forecaster with the given sample window.
func NewCostForecaster(maxAge time.Duration, maxSamples int) *CostForecaster {
	return &CostForecaster{
		maxAge: maxAge,
		window: maxSamples,
	}
}

// Record adds a cost observation.
func (f *CostForecaster) Record(costUSD float64) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.samples = append(f.samples, costSample{
		timestamp: time.Now(),
		costUSD:   costUSD,
	})

	// Trim old samples
	f.trimLocked()
}

// Forecast returns the projected costs based on recent spend velocity.
func (f *CostForecaster) Forecast(budgetUSD float64) ForecastResult {
	f.mu.RLock()
	defer f.mu.RUnlock()

	if len(f.samples) < 2 {
		return ForecastResult{Confidence: "low", Status: budgetStatusFor(budgetUSD, 0, 0), SamplesUsed: len(f.samples)}
	}

	// Only the samples since the most recent counter reset are comparable.
	// vLLM zeroes its counters on restart — the README says so in the
	// inference_cost_usd row — so a decreasing reading starts a new counter
	// epoch and everything before it measures a different counter.
	//
	// The previous code recognised the reset (`if costDelta < 0 { costDelta =
	// last.costUSD }`) and then divided the post-reset cost by the PRE-reset
	// elapsed time. Measured 2026-12-18 on samples $90 @ 0h, $99 @ 9h, $1 @
	// 10h: it reported $0.100/hr where the truth was $1.000/hr, a 10x
	// under-report. The factor is elapsed_total / elapsed_since_reset, so it
	// is unbounded and always in the under-reporting direction.
	epoch := f.samples[epochStartLocked(f.samples):]
	if len(epoch) < 2 {
		// A reset landed on the last sample. One reading cannot give a rate,
		// and the honest answer is that we do not have one yet.
		return ForecastResult{
			CurrentSpendUSD: f.samples[len(f.samples)-1].costUSD,
			Confidence:      "low",
			Status:          budgetStatusFor(budgetUSD, f.samples[len(f.samples)-1].costUSD, 0),
			SamplesUsed:     len(epoch),
		}
	}

	first := epoch[0]
	last := epoch[len(epoch)-1]

	elapsed := last.timestamp.Sub(first.timestamp)
	if elapsed <= 0 {
		return ForecastResult{
			CurrentSpendUSD: last.costUSD,
			Confidence:      "low",
			Status:          budgetStatusFor(budgetUSD, last.costUSD, 0),
			SamplesUsed:     len(epoch),
		}
	}

	hoursElapsed := elapsed.Hours()
	spendPerHour := (last.costUSD - first.costUSD) / hoursElapsed

	result := ForecastResult{
		CurrentSpendUSD:     last.costUSD,
		SpendRatePerHour:    spendPerHour,
		ProjectedDailyUSD:   spendPerHour * HoursPerDay,
		ProjectedMonthlyUSD: spendPerHour * HoursPerDay * AvgDaysPerMonth,
		Status:              budgetStatusFor(budgetUSD, last.costUSD, spendPerHour),
		SamplesUsed:         len(epoch),
	}

	if result.Status == BudgetProjected {
		result.DaysUntilBudget = ((budgetUSD - last.costUSD) / spendPerHour) / HoursPerDay
	}

	// Confidence is computed from the samples the rate was actually computed
	// from, not from everything retained: after a reset, twenty pre-reset
	// samples say nothing about the current epoch.
	switch {
	case len(epoch) >= 20 && hoursElapsed >= 1:
		result.Confidence = "high"
	case len(epoch) >= 5 && hoursElapsed >= 0.25:
		result.Confidence = "medium"
	default:
		result.Confidence = "low"
	}

	// Round values
	result.SpendRatePerHour = math.Round(result.SpendRatePerHour*1000) / 1000
	result.ProjectedDailyUSD = math.Round(result.ProjectedDailyUSD*100) / 100
	result.ProjectedMonthlyUSD = math.Round(result.ProjectedMonthlyUSD*100) / 100
	result.DaysUntilBudget = math.Round(result.DaysUntilBudget*10) / 10

	return result
}

// SampleCount returns the current number of samples.
func (f *CostForecaster) SampleCount() int {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return len(f.samples)
}

// epochStartLocked returns the index of the first sample belonging to the
// current counter epoch: the position of the most recent decreasing step, or 0
// if the counter never went backwards.
func epochStartLocked(samples []costSample) int {
	start := 0
	for i := 1; i < len(samples); i++ {
		if samples[i].costUSD < samples[i-1].costUSD {
			start = i
		}
	}
	return start
}

// budgetStatusFor names which of the four states DaysUntilBudget is in. It is
// a separate function so every early return above answers the question rather
// than leaving the field at a zero value that means three things.
func budgetStatusFor(budgetUSD, spendUSD, ratePerHour float64) BudgetStatus {
	switch {
	case budgetUSD <= 0:
		return BudgetNotConfigured
	case spendUSD >= budgetUSD:
		return BudgetExceeded
	case ratePerHour <= 0:
		return BudgetNoSpend
	default:
		return BudgetProjected
	}
}

func (f *CostForecaster) trimLocked() {
	cutoff := time.Now().Add(-f.maxAge)

	// Remove old samples
	i := 0
	for i < len(f.samples) && f.samples[i].timestamp.Before(cutoff) {
		i++
	}
	if i > 0 {
		f.samples = f.samples[i:]
	}

	// Cap to max window
	if len(f.samples) > f.window {
		f.samples = f.samples[len(f.samples)-f.window:]
	}
}
