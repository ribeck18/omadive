package clickbench

import (
	"encoding/csv"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"time"
)

// Click comes from the page's trusted click handler. At and Since are epoch
// milliseconds at click and at illumination of the corresponding target.
type Click struct {
	Hit       bool
	At, Since float64
}

type Timing struct {
	FrameSent, Received, Executed time.Time
}

type Result struct {
	Hits, Attempts      int
	CPM, Accuracy       float64
	clicks              []Click
	change, model, exec []float64
}

// Summarize scores only clicks confirmed by the page within its time limit.
// Missing timings never remove a miss or increase the score.
func Summarize(duration time.Duration, clicks []Click, timings []Timing) Result {
	r := Result{Attempts: len(clicks), clicks: clicks}
	for i, click := range clicks {
		if click.Hit {
			r.Hits++
		}
		if i >= len(timings) {
			continue
		}
		t := timings[i]
		// A burst based on a stale frame can precede the current target.
		// Leave that interval unmeasured instead of reporting zero.
		change := float64(t.FrameSent.UnixMicro())/1000 - click.Since
		if change < 0 || t.FrameSent.IsZero() {
			change = math.NaN()
		}
		r.change = append(r.change, change)
		r.model = append(r.model, elapsedMS(t.FrameSent, t.Received))
		r.exec = append(r.exec, elapsedMS(t.Received, t.Executed))
	}
	if duration > 0 {
		r.CPM = float64(r.Hits) / duration.Minutes()
	}
	if r.Attempts > 0 {
		r.Accuracy = 100 * float64(r.Hits) / float64(r.Attempts)
	}
	return r
}

func elapsedMS(start, end time.Time) float64 {
	if start.IsZero() || end.Before(start) {
		return math.NaN()
	}
	return float64(end.Sub(start)) / float64(time.Millisecond)
}

func (r Result) String() string {
	return fmt.Sprintf("%d/%d hits  %.1f%% accuracy  %.1f hits/min  p50/p95 ms  change %s  model %s  exec %s",
		r.Hits, r.Attempts, r.Accuracy, r.CPM, percentiles(r.change), percentiles(r.model), percentiles(r.exec))
}

func percentiles(values []float64) string {
	v := slices.DeleteFunc(slices.Clone(values), math.IsNaN)
	if len(v) == 0 {
		return "—"
	}
	slices.Sort(v)
	return fmt.Sprintf("%.2f/%.2f", v[(len(v)-1)/2], v[(len(v)*95-1)/100])
}

func (r Result) WriteCSV(w io.Writer, provider string) error {
	out := csv.NewWriter(w)
	header := []string{"provider", "attempt", "hit", "at_ms", "target_since_ms", "t_change_detect_ms", "t_model_rtt_ms", "t_exec_ms"}
	if err := out.Write(header); err != nil {
		return err
	}
	ms := func(n float64) string {
		if math.IsNaN(n) {
			return ""
		}
		return strconv.FormatFloat(n, 'f', 3, 64)
	}
	for i, c := range r.clicks {
		row := []string{provider, strconv.Itoa(i + 1), strconv.FormatBool(c.Hit), ms(c.At), ms(c.Since), "", "", ""}
		if i < len(r.change) {
			row[5], row[6], row[7] = ms(r.change[i]), ms(r.model[i]), ms(r.exec[i])
		}
		if err := out.Write(row); err != nil {
			return err
		}
	}
	out.Flush()
	return out.Error()
}
