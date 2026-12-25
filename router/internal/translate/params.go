package translate

import "encoding/json"

// forwardedParams are the request settings, by OpenAI chat-completions name,
// that ingress carries to workers in InferenceRequest.Params. It is an
// allowlist rather than "everything unknown" so a caller cannot set what the
// worker owns: llama.cpp's chat_template, cache_prompt and slot selection, or
// stream_options, which the worker relies on to get usage back. n and logprobs
// are left out because the router returns one choice and no log-probabilities.
var forwardedParams = map[string]bool{
	"response_format":      true,
	"seed":                 true,
	"frequency_penalty":    true,
	"presence_penalty":     true,
	"logit_bias":           true,
	"reasoning_effort":     true,
	"parallel_tool_calls":  true,
	"chat_template_kwargs": true,
	// llama.cpp sampling and constrained-output extensions.
	"top_k":          true,
	"min_p":          true,
	"typical_p":      true,
	"repeat_penalty": true,
	"json_schema":    true,
	"grammar":        true,
}

// collectParams picks the forwarded settings out of a decoded request body.
// JSON null is treated as absent.
func collectParams(body map[string]json.RawMessage) map[string]json.RawMessage {
	var out map[string]json.RawMessage
	for k, v := range body {
		if !forwardedParams[k] || isNull(v) {
			continue
		}
		setParam(&out, k, v)
	}
	return out
}

func setParam(params *map[string]json.RawMessage, key string, v json.RawMessage) {
	if *params == nil {
		*params = map[string]json.RawMessage{}
	}
	(*params)[key] = v
}

func isNull(v json.RawMessage) bool {
	return len(v) == 0 || string(v) == "null"
}

// ForwardsParam reports whether ingress carries a setting to workers.
func ForwardsParam(name string) bool { return forwardedParams[name] }
