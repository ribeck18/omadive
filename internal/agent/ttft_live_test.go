package agent

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/config"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/llm"
	"github.com/ribeck18/omadive/internal/screen"
)

// TestLiveTTFT measures the floor of one model call (time to first token)
// with the real OpenRouter key, for a few routing and prompt choices. It
// costs a few cents, so it only runs with OMADIVE_LIVE_LLM=1.
func TestLiveTTFT(t *testing.T) {
	if os.Getenv("OMADIVE_LIVE_LLM") != "1" {
		t.Skip("set OMADIVE_LIVE_LLM=1 to call OpenRouter")
	}
	cfg, _ := config.Load()
	key := cfg.ResolveAPIKey()
	if key == "" {
		t.Skip("no OpenRouter key")
	}
	ctx := context.Background()
	cat, _ := LoadCatalog(ctx)
	cheats := ""
	var shot *screen.Shot
	if h, err := hypr.New(); err == nil {
		if b, err := h.Binds(); err == nil {
			cheats = Cheatsheet(b)
		}
		if m, err := h.FocusedMonitor(); err == nil {
			shot, _ = screen.Capture(ctx, m, screen.Options{})
		}
	}
	full := BuildSystem(cheats, cat.Prompt())
	c := llm.New(cfg.BaseURL, key)
	if _, err := c.Warm(ctx); err != nil {
		t.Fatal(err)
	}
	f := false
	pinned := &llm.Provider{Order: []string{"amazon-bedrock"}, AllowFallbacks: &f}
	vertex := &llm.Provider{Order: []string{"google-vertex"}, AllowFallbacks: &f}
	latency := &llm.Provider{Sort: "latency"}

	type variant struct {
		name   string
		system string
		prov   *llm.Provider
		image  bool
		cached bool // the same screenshot every time, marked for caching
		maxTok int
		width  int // screenshot width (default 1280)
		images int // screenshots in the context (default 1)
	}
	vs := []variant{
		{"sort=latency, full prompt", full, latency, false, false, 0, 0, 0},
		{"pinned bedrock, full prompt", full, pinned, false, false, 0, 0, 0},
		{"pinned vertex, full prompt", full, vertex, false, false, 0, 0, 0},
		{"pinned bedrock, base prompt only", basePrompt, pinned, false, false, 0, 0, 0},
		{"pinned bedrock, full prompt + new screenshot", full, pinned, true, false, 0, 0, 0},
		{"pinned bedrock, full prompt + cached screenshot", full, pinned, true, true, 0, 0, 0},
		{"pinned bedrock, full prompt, max_tokens 1024", full, pinned, false, false, 1024, 0, 0},
		{"pinned bedrock, cached screenshot 1024 wide", full, pinned, true, true, 0, 1024, 1},
		{"pinned bedrock, cached screenshot 768 wide", full, pinned, true, true, 0, 768, 1},
		{"pinned bedrock, 3 cached screenshots 1280 wide", full, pinned, true, true, 0, 1280, 3},
	}
	if only := os.Getenv("OMADIVE_TTFT_ONLY"); only != "" {
		var keep []variant
		for _, v := range vs {
			if strings.Contains(v.name, only) {
				keep = append(keep, v)
			}
		}
		vs = keep
	}
	for _, v := range vs {
		var ttfts []time.Duration
		var cached, in int
		provs := map[string]int{}
		for i := 0; i < 5; i++ {
			user := []llm.Part{llm.Text("Reply with exactly: click 100 200")}
			if v.image && shot != nil {
				sh := shot
				if v.width > 0 && v.width != shot.Width {
					sh, _ = screen.Capture(ctx, shot.Monitor, screen.Options{MaxWidth: v.width, MaxHeight: v.width * 10 / 16})
					if i == 0 {
						t.Logf("%d px wide screenshot: %d KB", sh.Width, len(sh.JPEG)/1024)
					}
					if v.cached {
						shot = sh // keep it identical across calls
					}
				}
				img := llm.JPEG(base64.StdEncoding.EncodeToString(sh.JPEG))
				for k := 1; k < v.images; k++ {
					user = append([]llm.Part{llm.JPEG(base64.StdEncoding.EncodeToString(sh.JPEG))}, user...)
				}
				if v.cached {
					img.CacheControl = llm.Ephemeral
					user = append([]llm.Part{img}, user...)
					user[1].Text += " " + time.Now().Format(time.RFC3339Nano) // only the text is new
				} else {
					user = append([]llm.Part{img}, user...) // uncached each time: a new frame
					user[1].Text += " " + time.Now().Format(time.RFC3339Nano)
				}
			}
			req := llm.Request{
				Model: cfg.Model,
				Messages: []llm.Message{
					{Role: "system", Content: []llm.Part{{Type: "text", Text: v.system, CacheControl: llm.Ephemeral}}},
					{Role: "user", Content: user},
				},
				MaxTokens: max(v.maxTok, 12),
				Reasoning: &llm.Reasoning{Effort: "none"},
				Provider:  v.prov,
			}
			out, err := c.Stream(ctx, req, llm.Handler{})
			if err != nil {
				t.Logf("%s: %v", v.name, err)
				break
			}
			provs[out.Provider]++
			if i == 0 {
				continue // first call writes the cache
			}
			ttfts = append(ttfts, out.FirstToken)
			cached += out.Usage.PromptDetails.CachedTokens
			in += out.Usage.PromptTokens
		}
		if len(ttfts) == 0 {
			continue
		}
		sort.Slice(ttfts, func(i, j int) bool { return ttfts[i] < ttfts[j] })
		t.Logf("%-48s ttft min %4dms  median %4dms  max %4dms  cached %d/%d tokens  providers %v",
			v.name, ttfts[0].Milliseconds(), ttfts[len(ttfts)/2].Milliseconds(), ttfts[len(ttfts)-1].Milliseconds(),
			cached, in, provs)
	}
}

// TestLiveSessionRealModel runs the live loop against the real model with a
// fake desktop: a real screenshot, recorded (not performed) actions, and the
// transcript of a request arriving word by word at speaking pace.
func TestLiveSessionRealModel(t *testing.T) {
	if os.Getenv("OMADIVE_LIVE_LLM") != "1" {
		t.Skip("set OMADIVE_LIVE_LLM=1 to call OpenRouter")
	}
	cfg, _ := config.Load()
	key := cfg.ResolveAPIKey()
	if key == "" {
		t.Skip("no OpenRouter key")
	}
	ctx := context.Background()
	h, err := hypr.New()
	if err != nil {
		t.Skip(err)
	}
	m, _ := h.FocusedMonitor()
	base, err := screen.Capture(ctx, m, screen.Options{})
	if err != nil {
		t.Fatal(err)
	}
	cat, _ := LoadCatalog(ctx)
	b, _ := h.Binds()

	var mu sync.Mutex
	var log []string
	t0 := time.Now()
	record := func(s string) error {
		mu.Lock()
		log = append(log, fmt.Sprintf("+%4dms %s", time.Since(t0).Milliseconds(), s))
		mu.Unlock()
		return nil
	}
	done := 0
	keys := &recKeys{rec: func(s string) { record(s); mu.Lock(); done++; mu.Unlock() }}
	ag := &Agent{
		LLM: llm.New(cfg.BaseURL, key),
		Settings: Settings{Model: cfg.Model, Reasoning: "none", MaxSteps: 8, Live: true,
			ProviderSort: cfg.ProviderSort, ProviderOrder: cfg.ProviderOrder},
		Hands: &Hands{Pointer: &nopPointer{}, Keys: keys, Run: execRunner, Apps: LoadApps(),
			TypeText: func(_ context.Context, s string) error { keys.rec("type " + s); return nil },
			Start:    func(name string, args ...string) error { keys.rec(name + " " + strings.Join(args, " ")); return nil }},
		Shoot: func(ctx context.Context) (*screen.Shot, error) {
			// Each action "changes" the screen a little.
			mu.Lock()
			n := done
			mu.Unlock()
			s := *base
			s.Thumb = append([]byte(nil), base.Thumb...)
			for i := 0; i < n*50 && i < 4000; i++ {
				s.Thumb[screen.ThumbW*2+2+i%100+(i/100)*screen.ThumbW] ^= 0x80
			}
			s.StartedAt, s.TakenAt = time.Now(), time.Now()
			return &s, nil
		},
		OnEvent: func(e Event) {
			if e.Kind == "usage" {
				record("llm " + e.Text)
			}
		},
	}
	ag.SetPrompts(Cheatsheet(b), cat.Prompt())
	_ = ag.Prime(ctx)

	t0 = time.Now()
	s := ag.StartLive(ctx, LiveOptions{First: base, Prewarm: true})
	words := strings.Fields("Open up Gmail in Google Chrome and draft an email to John Doe saying I'll be ten minutes late, and send it.")
	for i := range words {
		time.Sleep(230 * time.Millisecond) // ~4 words a second, partials every 250 ms
		s.Hear(strings.Join(words[:i+1], " "), false)
	}
	time.Sleep(500 * time.Millisecond) // end-of-speech silence
	record("FINAL transcript")
	s.Hear(strings.Join(words, " "), true)
	res, err := s.Wait()
	mu.Lock()
	defer mu.Unlock()
	t.Logf("timeline:\n%s", strings.Join(log, "\n"))
	t.Logf("result %+v err %v; %s", res, err, s.Timing())
	for i, m := range s.history {
		if m.Role == "assistant" {
			t.Logf("model reply %d: %q", i, m.Content)
		}
	}
}

type recKeys struct{ rec func(string) }

func (k *recKeys) Click(b input.Button, n int) error { k.rec(fmt.Sprintf("click x%d", n)); return nil }
func (k *recKeys) Press(input.Button) error          { return nil }
func (k *recKeys) Release(input.Button) error        { return nil }
func (k *recKeys) Scroll(dx, dy int) error           { k.rec(fmt.Sprintf("scroll %d", dy)); return nil }
func (k *recKeys) Combo(c string) error              { k.rec("key " + c); return nil }

type nopPointer struct{}

func (nopPointer) MoveCursor(x, y float64) error        { return nil }
func (nopPointer) CursorPos() (float64, float64, error) { return 0, 0, nil }
