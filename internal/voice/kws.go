package voice

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	sherpa "github.com/k2-fsa/sherpa-onnx-go-linux"
)

const (
	kwsBoost     = 1.0  // per-token boosting score
	kwsThreshold = 0.10 // trigger threshold (sherpa default 0.25). TTS sweep: 0.05-0.15 identical, 0 false alarms; ASR re-verifies the word
	kwsSuffix    = "epoch-12-avg-2-chunk-16-left-64.int8.onnx"
	stopKeyword  = "STOP"
)

func loadVocab(tokensPath string) (map[string]bool, error) {
	f, err := os.Open(tokensPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	v := map[string]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fs := strings.Fields(sc.Text())
		if len(fs) >= 1 {
			v[fs[0]] = true
		}
	}
	return v, sc.Err()
}

// newKWS builds the keyword spotter for word. Keyword token sequences are
// derived from the model's own vocabulary (see KeywordLines); for "omadive"
// the sentencepiece model gives "▁O MA DI VE".
func newKWS(dir, word string, direct bool) (*sherpa.KeywordSpotter, string, error) {
	vocab, err := loadVocab(filepath.Join(dir, "tokens.txt"))
	if err != nil {
		return nil, "", err
	}
	threshold := float32(kwsThreshold)
	if direct {
		// No second-pass recognizer to reject false positives in direct mode.
		threshold = 0.25
	}
	lines := KeywordLines(word, vocab, kwsBoost, threshold)
	if len(lines) == 0 {
		return nil, "", fmt.Errorf("cannot tokenize wake word %q with the keyword model vocabulary", word)
	}
	if direct && !strings.EqualFold(strings.TrimSpace(word), stopKeyword) {
		lines = append(lines, KeywordLines(stopKeyword, vocab, kwsBoost, threshold)...)
	}
	kw := strings.Join(lines, "\n") + "\n"
	sp := newKWSWithKeywords(dir, kw, kwsBoost, threshold)
	if sp == nil {
		return nil, "", fmt.Errorf("failed to load keyword spotter")
	}
	return sp, kw, nil
}

func newKWSWithKeywords(dir, keywords string, boost, threshold float32) *sherpa.KeywordSpotter {
	c := sherpa.KeywordSpotterConfig{}
	c.FeatConfig = sherpa.FeatureConfig{SampleRate: sampleRate, FeatureDim: 80}
	c.ModelConfig.Transducer = sherpa.OnlineTransducerModelConfig{
		Encoder: filepath.Join(dir, "encoder-"+kwsSuffix),
		Decoder: filepath.Join(dir, "decoder-"+kwsSuffix),
		Joiner:  filepath.Join(dir, "joiner-"+kwsSuffix),
	}
	c.ModelConfig.Tokens = filepath.Join(dir, "tokens.txt")
	c.ModelConfig.NumThreads = 1
	c.ModelConfig.Provider = "cpu"
	c.MaxActivePaths = 4
	c.KeywordsScore = boost
	c.KeywordsThreshold = threshold
	c.KeywordsBuf = keywords
	c.KeywordsBufSize = len(keywords)
	return sherpa.NewKeywordSpotter(&c)
}
