package clickbench

import (
	"bytes"
	"encoding/csv"
	"math"
	"testing"
	"time"
)

func TestScoreUsesPageLog(t *testing.T) {
	start := time.Unix(1, 0)
	timing := Timing{start, start.Add(13 * time.Millisecond), start.Add(16 * time.Millisecond)}
	r := Summarize(30*time.Second, []Click{{Hit: true, At: 1016, Since: 980}, {Hit: false, At: 1031, Since: 1016}, {Hit: true, At: 1040, Since: 1016}}, []Timing{timing, timing})
	if r.Hits != 2 || r.Attempts != 3 || r.CPM != 4 || math.Abs(r.Accuracy-66.667) > .001 {
		t.Fatal(r)
	}
	var b bytes.Buffer
	if err := r.WriteCSV(&b, "local"); err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(&b).ReadAll()
	if err != nil || len(rows) != 4 || rows[1][5] != "20.000" || rows[1][6] != "13.000" || rows[1][7] != "3.000" || rows[2][5] != "" || rows[3][6] != "" {
		t.Fatalf("unexpected CSV %v, error %v", rows, err)
	}
}
