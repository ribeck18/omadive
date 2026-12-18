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
func newKWS(dir, word string) (*sherpa.KeywordSpotter, string, error) {
	vocab, err := loadVocab(filepath.Join(dir, "tokens.txt"))
	if err != nil {
		return nil, "", err
	}
	lines := KeywordLines(word, vocab, kwsBoost, kwsThreshold)
	if len(lines) == 0 {
		return nil, "", fmt.Errorf("cannot tokenize wake word %q with the keyword model vocabulary", word)
	}
	kw := strings.Join(lines, "\n") + "\n"
	sp := newKWSWithKeywords(dir, kw, kwsBoost, kwsThreshold)
	if sp == nil {
		return nil, "", fmt.Errorf("failed to load keyword spotter")
	}
	return sp, kw, nil
}

func newKWSWithKeywords(dir, keywords string, boost, threshold float32) *sherpa.KeywordSpotter {
	c := sherpa.KeywordSpotterConfig{}
	c.FeatConfig = sherpa.FeatureConfig{SampleRate: sampleRate, FeatureDim: 80}
	const suffix = "epoch-12-avg-2-chunk-16-left-64.int8.onnx"
	c.ModelConfig.Transducer = sherpa.OnlineTransducerModelConfig{
		Encoder: filepath.Join(dir, "encoder-"+suffix),
		Decoder: filepath.Join(dir, "decoder-"+suffix),
		Joiner:  filepath.Join(dir, "joiner-"+suffix),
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
