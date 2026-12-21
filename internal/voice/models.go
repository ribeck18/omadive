package voice

import (
	"archive/tar"
	"compress/bzip2"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

const (
	asrDirName = "sherpa-onnx-nemo-parakeet-tdt-0.6b-v2-int8"
	kwsDirName = "sherpa-onnx-kws-zipformer-gigaspeech-3.3M-2024-01-01"
	vadFile    = "silero_vad.onnx"

	releaseBase = "https://github.com/k2-fsa/sherpa-onnx/releases/download/"
)

type modelPaths struct {
	ASRDir, KWSDir, VAD string
}

func pathsFor(dir string) modelPaths {
	return modelPaths{
		ASRDir: filepath.Join(dir, asrDirName),
		KWSDir: filepath.Join(dir, kwsDirName),
		VAD:    filepath.Join(dir, vadFile),
	}
}

func fileOK(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Size() > 0
}

func asrPresent(d string) bool {
	return fileOK(filepath.Join(d, "encoder.int8.onnx")) && fileOK(filepath.Join(d, "decoder.int8.onnx")) &&
		fileOK(filepath.Join(d, "joiner.int8.onnx")) && fileOK(filepath.Join(d, "tokens.txt"))
}

func kwsPresent(d string) bool {
	return fileOK(filepath.Join(d, "encoder-"+kwsSuffix)) && fileOK(filepath.Join(d, "decoder-"+kwsSuffix)) &&
		fileOK(filepath.Join(d, "joiner-"+kwsSuffix)) && fileOK(filepath.Join(d, "tokens.txt"))
}

// WakeModelPresent reports whether local wake and stop detection is available.
func WakeModelPresent(dir string) bool { return kwsPresent(pathsFor(dir).KWSDir) }

// CoreModelsPresent reports whether the lightweight local models needed for
// VAD and wake-word spotting exist under dir (used by cloud STT backends).
func CoreModelsPresent(dir string) bool {
	p := pathsFor(dir)
	return kwsPresent(p.KWSDir) && fileOK(p.VAD)
}

// ModelsPresent reports whether all required models (including local Parakeet ASR) exist under dir.
func ModelsPresent(dir string) bool {
	p := pathsFor(dir)
	return asrPresent(p.ASRDir) && kwsPresent(p.KWSDir) && fileOK(p.VAD)
}

type progressReader struct {
	r        io.Reader
	done     int64
	total    int64
	name     string
	cb       func(string, int64, int64)
	lastEmit time.Time
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.done += int64(n)
	if p.cb != nil && (time.Since(p.lastEmit) > 100*time.Millisecond || err != nil) {
		p.lastEmit = time.Now()
		p.cb(p.name, p.done, p.total)
	}
	return n, err
}

func httpGet(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		resp.Body.Close()
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return resp, nil
}

func downloadFile(ctx context.Context, url, dest, name string, progress func(string, int64, int64)) error {
	resp, err := httpGet(ctx, url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	tmp := dest + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	pr := &progressReader{r: resp.Body, total: resp.ContentLength, name: name, cb: progress}
	_, err = io.Copy(f, pr)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dest)
}

// downloadTarBz2 streams url, extracts into a temp dir under dir, then
// atomically renames the archive's single top-level directory to dir/want.
func downloadTarBz2(ctx context.Context, url, dir, want, name string, progress func(string, int64, int64)) error {
	resp, err := httpGet(ctx, url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	tmp, err := os.MkdirTemp(dir, ".extract-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	pr := &progressReader{r: resp.Body, total: resp.ContentLength, name: name, cb: progress}
	tr := tar.NewReader(bzip2.NewReader(pr))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("extract %s: %w", name, err)
		}
		target := filepath.Join(tmp, filepath.Clean("/"+h.Name))
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(h.Mode)&0o777|0o600)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, tr)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return fmt.Errorf("extract %s: %w", h.Name, err)
			}
		}
	}
	src := filepath.Join(tmp, want)
	if _, err := os.Stat(src); err != nil {
		return fmt.Errorf("archive %s did not contain %s", name, want)
	}
	dst := filepath.Join(dir, want)
	os.RemoveAll(dst)
	if err := os.Rename(src, dst); err != nil {
		return err
	}
	if progress != nil {
		progress(name, pr.total, pr.total)
	}
	return nil
}

// EnsureWakeModel installs just the optional keyword spotter for direct audio.
func EnsureWakeModel(ctx context.Context, dir string, progress func(name string, done, total int64)) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if WakeModelPresent(dir) {
		return nil
	}
	if err := downloadTarBz2(ctx, releaseBase+"kws-models/"+kwsDirName+".tar.bz2", dir, kwsDirName, "wake-word model", progress); err != nil {
		return err
	}
	if !WakeModelPresent(dir) {
		return fmt.Errorf("wake-word model incomplete after download in %s", dir)
	}
	return nil
}

// EnsureCoreModels downloads and extracts the VAD and wake-word models into dir.
func EnsureCoreModels(ctx context.Context, dir string, progress func(name string, done, total int64)) error {
	if err := EnsureWakeModel(ctx, dir, progress); err != nil {
		return err
	}
	p := pathsFor(dir)
	if !fileOK(p.VAD) {
		if err := downloadFile(ctx, releaseBase+"asr-models/"+vadFile, p.VAD, "silero-vad", progress); err != nil {
			return err
		}
	}
	if !CoreModelsPresent(dir) {
		return fmt.Errorf("core voice models incomplete after download in %s", dir)
	}
	return nil
}

// EnsureModels downloads and extracts any missing models into dir.
// progress (optional) receives (model name, bytes done, total bytes).
func EnsureModels(ctx context.Context, dir string, progress func(name string, done, total int64)) error {
	if err := EnsureCoreModels(ctx, dir, progress); err != nil {
		return err
	}
	p := pathsFor(dir)
	if !asrPresent(p.ASRDir) {
		if err := downloadTarBz2(ctx, releaseBase+"asr-models/"+asrDirName+".tar.bz2", dir, asrDirName, "parakeet-tdt-0.6b-v2", progress); err != nil {
			return err
		}
	}
	if !ModelsPresent(dir) {
		return fmt.Errorf("models incomplete after download in %s", dir)
	}
	return nil
}
