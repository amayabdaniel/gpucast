package metrics

import (
	"math"
	"testing"
	"time"
)

// at builds a forecaster whose samples are exactly the given (hoursAgo, cost)
// pairs, so every test below states its own clock instead of sleeping.
func at(maxAge time.Duration, pairs ...[2]float64) *CostForecaster {
	f := NewCostForecaster(maxAge, 1000)
	now := time.Now()
	f.mu.Lock()
	for _, p := range pairs {
		f.samples = append(f.samples, costSample{
			timestamp: now.Add(-time.Duration(p[0] * float64(time.Hour))),
			costUSD:   p[1],
		})
	}
	f.mu.Unlock()
	return f
}

// The month length is the figure, not a band. TestCostForecaster_BasicForecast
// asserted ProjectedMonthlyUSD in [600, 840] — a ±17% window around 720, which
// admits both 30 days (720.00) and 30.4375 days (730.50). A test that cannot
// tell the two constants apart is not testing the constant.
func TestForecast_MonthlyProjectionUsesTheMeanGregorianMonth(t *testing.T) {
	if AvgDaysPerMonth != 365.25/12 {
		t.Fatalf("AvgDaysPerMonth = %v, want 365.25/12 = %v", AvgDaysPerMonth, 365.25/12)
	}

	// $1/hr exactly.
	r := at(24*time.Hour, [2]float64{2, 0}, [2]float64{0, 2}).Forecast(0)

	if r.SpendRatePerHour != 1.0 {
		t.Fatalf("rate = %v, want exactly 1.0 (the rest of this test reads off it)", r.SpendRatePerHour)
	}
	if want := 730.50; r.ProjectedMonthlyUSD != want {
		t.Errorf("ProjectedMonthlyUSD = %.2f, want %.2f", r.ProjectedMonthlyUSD, want)
	}
	if r.ProjectedMonthlyUSD == 720.00 {
		t.Error("ProjectedMonthlyUSD is 720.00 — a 30-day month, under-reporting by 1.44%")
	}
	if want := 24.00; r.ProjectedDailyUSD != want {
		t.Errorf("ProjectedDailyUSD = %.2f, want %.2f", r.ProjectedDailyUSD, want)
	}
}

// vLLM zeroes its counters on restart (README, inference_cost_usd row). The
// old code spotted the reset and then divided the post-reset cost by the
// pre-reset elapsed time.
func TestForecast_RateIsMeasuredFromTheCurrentCounterEpoch(t *testing.T) {
	// $90 at 11h ago, $99 at 2h ago, restart, $1 at 1h ago, $2 now.
	// The live epoch is the last two samples: $1 over 1 hour.
	f := at(24*time.Hour,
		[2]float64{11, 90}, [2]float64{2, 99},
		[2]float64{1, 1}, [2]float64{0, 2})

	r := f.Forecast(0)

	if r.SpendRatePerHour != 1.0 {
		t.Errorf("rate = $%.3f/hr, want $1.000/hr from the post-reset epoch", r.SpendRatePerHour)
	}
	if r.SamplesUsed != 2 {
		t.Errorf("SamplesUsed = %d, want 2 (the post-reset samples)", r.SamplesUsed)
	}
	if n := f.SampleCount(); n != 4 {
		t.Errorf("SampleCount = %d, want 4 — the pre-reset samples are retained, just not used", n)
	}
	// The specific wrong answer the old arithmetic gave: 1.00 USD / 11h.
	if math.Abs(r.SpendRatePerHour-1.0/11.0) < 0.01 {
		t.Error("rate matches post-reset-cost over pre-reset-elapsed — the old denominator")
	}
}

// A reset on the newest sample leaves one reading in the epoch. One reading is
// not a rate, and reporting the old epoch's rate would be reporting a counter
// that no longer exists.
func TestForecast_ResetOnTheNewestSampleYieldsNoRate(t *testing.T) {
	r := at(24*time.Hour, [2]float64{2, 90}, [2]float64{1, 99}, [2]float64{0, 1}).Forecast(0)

	if r.SpendRatePerHour != 0 {
		t.Errorf("rate = %v, want 0: a single post-reset reading cannot give one", r.SpendRatePerHour)
	}
	if r.SamplesUsed != 1 {
		t.Errorf("SamplesUsed = %d, want 1", r.SamplesUsed)
	}
	if r.Confidence != "low" {
		t.Errorf("Confidence = %q, want low", r.Confidence)
	}
	if r.CurrentSpendUSD != 1 {
		t.Errorf("CurrentSpendUSD = %v, want 1 — the current counter's value is still known", r.CurrentSpendUSD)
	}
}

// Confidence counted every retained sample, so twenty readings of a counter
// that has since restarted reported "high" about an epoch holding two.
func TestForecast_ConfidenceCountsOnlyTheCurrentEpoch(t *testing.T) {
	pairs := make([][2]float64, 0, 26)
	for i := 0; i < 25; i++ { // 25 samples over 2h, ascending
		pairs = append(pairs, [2]float64{3 - float64(i)*0.08, float64(i) * 0.5})
	}
	pairs = append(pairs, [2]float64{0.5, 0.1}, [2]float64{0, 0.2}) // restart
	r := at(24*time.Hour, pairs...).Forecast(0)

	if r.SamplesUsed != 2 {
		t.Fatalf("SamplesUsed = %d, want 2", r.SamplesUsed)
	}
	// Asserting the exact level, not merely "not high". With `Confidence !=
	// "high"` this test missed a mutation that counted every retained sample:
	// 27 samples cleared the >=20 arm but the epoch's 0.5h failed its >=1h
	// companion, so it landed on "medium" and the test passed. Two samples
	// over half an hour is "low" and nothing else.
	if r.Confidence != "low" {
		t.Errorf("Confidence = %q off %d samples in the live epoch, want low", r.Confidence, r.SamplesUsed)
	}

	// The case above leaves the `>=20 samples && >=1h` arm untested: its
	// companion hour condition is false either way at a half-hour epoch, so
	// mutating that arm's count changes nothing. This fixture puts the live
	// epoch over an hour while holding it at two samples, which is the only
	// shape where the >=20 half is the deciding term.
	long := make([][2]float64, 0, 27)
	for i := 0; i < 25; i++ {
		long = append(long, [2]float64{6 - float64(i)*0.08, float64(i) * 0.5})
	}
	long = append(long, [2]float64{2, 0.1}, [2]float64{0, 0.2}) // restart, then 2h
	rl := at(24*time.Hour, long...).Forecast(0)

	if rl.SamplesUsed != 2 {
		t.Fatalf("long epoch: SamplesUsed = %d, want 2", rl.SamplesUsed)
	}
	if rl.Confidence != "low" {
		t.Errorf("long epoch: Confidence = %q off 2 samples spanning 2h, want low", rl.Confidence)
	}
}

// Confidence must still reach high on a long clean run — without this the test
// above would also pass if confidence were hardcoded to "low".
func TestForecast_ConfidenceStillReachesHigh(t *testing.T) {
	pairs := make([][2]float64, 0, 25)
	for i := 0; i < 25; i++ {
		pairs = append(pairs, [2]float64{3 - float64(i)*0.08, float64(i) * 0.5})
	}
	r := at(24*time.Hour, pairs...).Forecast(0)
	if r.Confidence != "high" {
		t.Errorf("Confidence = %q, want high (25 samples over ~2h, no reset)", r.Confidence)
	}
}

// DaysUntilBudget was 0.0 in three contradictory states. The value stays 0 in
// all three — what changed is that they are now distinguishable.
func TestForecast_BudgetStatusSeparatesTheThreeZeroes(t *testing.T) {
	cases := []struct {
		name   string
		f      *CostForecaster
		budget float64
		want   BudgetStatus
		days   float64
	}{
		{"no budget configured", at(24*time.Hour, [2]float64{1, 0}, [2]float64{0, 5}), 0, BudgetNotConfigured, 0},
		{"budget already exceeded", at(24*time.Hour, [2]float64{1, 0}, [2]float64{0, 150}), 100, BudgetExceeded, 0},
		{"spending nothing", at(24*time.Hour, [2]float64{1, 5}, [2]float64{0, 5}), 100, BudgetNoSpend, 0},
		{"ninety hours of runway", at(24*time.Hour, [2]float64{1, 9}, [2]float64{0, 10}), 100, BudgetProjected, 3.8},
	}
	seen := map[BudgetStatus]bool{}
	for _, c := range cases {
		r := c.f.Forecast(c.budget)
		if r.Status != c.want {
			t.Errorf("%s: Status = %q, want %q", c.name, r.Status, c.want)
		}
		if r.DaysUntilBudget != c.days {
			t.Errorf("%s: DaysUntilBudget = %.1f, want %.1f", c.name, r.DaysUntilBudget, c.days)
		}
		seen[r.Status] = true
	}
	// Without this the table would pass if every case returned the same
	// status and every `want` were edited to match it.
	if len(seen) != 4 {
		t.Errorf("the four states produced %d distinct statuses, want 4", len(seen))
	}
}

// Below two samples there is no epoch to speak of, and the budget question
// still has an answer.
func TestForecast_StatusIsAnsweredOnEveryEarlyReturn(t *testing.T) {
	empty := NewCostForecaster(time.Hour, 10).Forecast(100)
	if empty.Status != BudgetNotConfigured && empty.Status != BudgetNoSpend {
		t.Errorf("no samples: Status = %q, want a named state and not the empty string", empty.Status)
	}
	if empty.Status == "" {
		t.Error("no samples: Status is the empty string")
	}

	// Two samples at the same instant: elapsed <= 0, the other early return.
	f := at(24*time.Hour, [2]float64{0, 150}, [2]float64{0, 150})
	if got := f.Forecast(100); got.Status != BudgetExceeded {
		t.Errorf("zero elapsed: Status = %q, want %q", got.Status, BudgetExceeded)
	}
}
