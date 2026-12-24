package stream

import "slices"

// Terra bills cache writes above plain input. With explicit-only caching the
// changing end of a request (screenshot, elapsed time, new words) is never
// written, only the prefixes that end at a breakpoint placed here.
var explicitCache = map[string]string{"mode": "explicit"}

// addFastPrefix starts a full request with the rules and the earlier requests.
// A lookup only considers marked boundaries, so the end of the previous
// request stays marked when a newer one follows it. That leaves one of the
// four writes for the history of the current request.
func (req *responseRequest) addFastPrefix(prompt string, memory *Memory) (hasPast bool, version uint64) {
	if prompt != "" {
		if req.openRouter {
			req.Input = append(req.Input, openRouterDeveloperMessage(req.Model, prompt))
		} else {
			req.Input = append(req.Input, fastDeveloperMessage(prompt))
			if req.Model == terraModel {
				req.PromptCacheOptions = explicitCache
			}
		}
	}
	past, last, version := memory.render()
	req.markEnd(past[:last])
	req.markEnd(past[last:])
	req.Input = append(req.Input, past...)
	return len(past) != 0, version
}

// linkedInput is what the server has yet to see when d continues its parent.
// The completed results are marked, the words and picture after them are not.
func (d decision) linkedInput() []any {
	items := slices.Clone(d.parent.results)
	d.request.markEnd(items)
	return append(items, d.delta...)
}

// markEnd places a breakpoint on the last plain user text. The message itself
// may be shared with memory and other looks, so only its slice entry changes.
func (req *responseRequest) markEnd(items []any) {
	if req.PromptCacheOptions == nil {
		return
	}
	for i, item := range slices.Backward(items) {
		msg, _ := item.(map[string]any)
		parts, _ := msg["content"].([]map[string]string)
		if msg["role"] != "user" || len(parts) != 1 || parts[0]["type"] != "input_text" {
			continue
		}
		items[i] = map[string]any{"role": "user", "content": []map[string]any{{
			"type": "input_text", "text": parts[0]["text"], "prompt_cache_breakpoint": explicitCache,
		}}}
		return
	}
}

// warmPrefix is a prefilled response that later speech can still start from.
type warmPrefix struct {
	link      responseLink
	promptVer uint64
}
