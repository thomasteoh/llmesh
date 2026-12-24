package llamacpp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"llmesh/pkg/types"
	"llmesh/pkg/upstream"
)

func TestInferUsageToUsageInfo(t *testing.T) {
	// A nil backend usage passes straight through as nil.
	if (*upstream.OpenAIUsage)(nil).Info() != nil {
		t.Error("nil OpenAIUsage should map to nil UsageInfo")
	}

	// prompt_tokens_details.cached_tokens is carried onto CacheReadTokens.
	var u upstream.OpenAIUsage
	if err := json.Unmarshal([]byte(`{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,"prompt_tokens_details":{"cached_tokens":80}}`), &u); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	got := u.Info()
	if got.PromptTokens != 100 || got.CompletionTokens != 20 || got.TotalTokens != 120 {
		t.Errorf("base token counts wrong: %+v", got)
	}
	if got.CacheReadTokens != 80 {
		t.Errorf("CacheReadTokens = %d, want 80", got.CacheReadTokens)
	}

	// A backend that reports no cache details leaves CacheReadTokens zero.
	var noCache upstream.OpenAIUsage
	if err := json.Unmarshal([]byte(`{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}`), &noCache); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if noCache.Info().CacheReadTokens != 0 {
		t.Error("CacheReadTokens should be 0 when backend reports no cache details")
	}
}

func TestProbeModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"object":"list","data":[{"id":"deepseek-v4-flash","object":"model"}]}`))
	}))
	defer srv.Close()

	got, ok := New(srv.URL, nil).ProbeModels(context.Background())
	if !ok || len(got) != 1 || got[0].ID != "deepseek-v4-flash" {
		t.Errorf("ProbeModels = %+v, %v, want deepseek-v4-flash", got, ok)
	}
}

func TestApplyHeaders(t *testing.T) {
	var gotAuth, gotCustom string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotCustom = r.Header.Get("X-Api-Key")
		w.Write([]byte(`{"object":"list","data":[{"id":"m","object":"model"}]}`))
	}))
	defer srv.Close()

	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer secret-key")
	hdr.Set("X-Api-Key", "gateway-token")
	New(srv.URL, hdr).ProbeModels(context.Background())

	if gotAuth != "Bearer secret-key" {
		t.Errorf("Authorization = %q, want %q", gotAuth, "Bearer secret-key")
	}
	if gotCustom != "gateway-token" {
		t.Errorf("X-Api-Key = %q, want %q", gotCustom, "gateway-token")
	}
}

func TestApplyHeaders_NilNoAuth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := r.Header.Get("Authorization"); h != "" {
			t.Errorf("unexpected Authorization header %q for nil headers", h)
		}
		w.Write([]byte(`{"object":"list","data":[{"id":"m","object":"model"}]}`))
	}))
	defer srv.Close()
	New(srv.URL, nil).ProbeModels(context.Background())
}

func TestProbeModels_Errors(t *testing.T) {
	cases := []struct {
		name    string
		handler http.HandlerFunc
	}{
		{"empty data", func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"object":"list","data":[]}`))
		}},
		{"server error", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}},
		{"malformed json", func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`not json`))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()
			if got, _ := New(srv.URL, nil).ProbeModels(context.Background()); len(got) != 0 {
				t.Errorf("expected no models, got %+v", got)
			}
		})
	}
}

// --- Backend timings ---

// inferTo runs one inference against a stub server and returns the usage handed
// to the final callback, which is where timings ride back to the router.
func inferTo(t *testing.T, stream bool, body string) *types.UsageInfo {
	t.Helper()
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&gotBody)
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
		}
		io.WriteString(w, body)
	}))
	defer srv.Close()

	var final *types.UsageInfo
	err := New(srv.URL, nil).Infer(context.Background(),
		types.InferenceRequest{Model: "m", Stream: stream},
		"",
		func(c Chunk) {
			if c.Done {
				final = c.Usage
			}
		})
	if err != nil {
		t.Fatalf("infer: %v", err)
	}
	// llama.cpp sends timings with the last chunk unasked. Asking for them on
	// every chunk costs both ends work per token for nothing.
	if _, asked := gotBody["timings_per_token"]; asked {
		t.Fatal("request asked for timings on every token")
	}
	return final
}

func TestInfer_ParsesBatchTimings(t *testing.T) {
	usage := inferTo(t, false, `{
		"choices":[{"message":{"content":"hi"},"finish_reason":"stop"}],
		"usage":{"prompt_tokens":800,"completion_tokens":100,"total_tokens":900},
		"timings":{"prompt_n":780,"prompt_ms":250.5,"predicted_n":100,"predicted_ms":1800}
	}`)
	if usage == nil || usage.Timings == nil {
		t.Fatalf("timings not carried through: %+v", usage)
	}
	if usage.PromptTokens != 800 || usage.CompletionTokens != 100 {
		t.Fatalf("usage mangled: %+v", usage)
	}
	got := usage.Timings
	if got.PromptN != 780 || got.PromptMS != 250.5 || got.PredictedN != 100 || got.PredictedMS != 1800 {
		t.Fatalf("timings: %+v", got)
	}
}

func TestInfer_ParsesStreamTimingsAndKeepsLatest(t *testing.T) {
	// llama.cpp repeats `timings` as running totals while streaming, so the final
	// set observed is the complete one. The usage-only chunk arrives after the
	// finish_reason chunk and must not clobber the timings collected earlier.
	usage := inferTo(t, true, `data: {"choices":[{"delta":{"content":"a"}}],"timings":{"prompt_n":780,"prompt_ms":250,"predicted_n":1,"predicted_ms":20}}

data: {"choices":[{"delta":{"content":"b"}}],"timings":{"prompt_n":780,"prompt_ms":250,"predicted_n":2,"predicted_ms":40}}

data: {"choices":[{"delta":{},"finish_reason":"stop"}]}

data: {"choices":[],"usage":{"prompt_tokens":800,"completion_tokens":2,"total_tokens":802}}

data: [DONE]

`)
	if usage == nil || usage.Timings == nil {
		t.Fatalf("timings not carried through: %+v", usage)
	}
	if usage.PromptTokens != 800 || usage.CompletionTokens != 2 {
		t.Fatalf("usage lost when merging timings: %+v", usage)
	}
	// The second chunk's totals, not the first.
	if usage.Timings.PredictedN != 2 || usage.Timings.PredictedMS != 40 {
		t.Fatalf("stale timings kept: %+v", usage.Timings)
	}
}

func TestInfer_NoTimingsFromBackendLeavesUsageAlone(t *testing.T) {
	// A plain OpenAI-compatible server reports no timings; usage must survive
	// untouched and Timings must stay nil so the router knows to fall back.
	usage := inferTo(t, false, `{
		"choices":[{"message":{"content":"hi"},"finish_reason":"stop"}],
		"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}
	}`)
	if usage == nil {
		t.Fatal("usage dropped")
	}
	if usage.Timings != nil {
		t.Fatalf("timings invented: %+v", usage.Timings)
	}
	if usage.PromptTokens != 10 || usage.CompletionTokens != 5 {
		t.Fatalf("usage mangled: %+v", usage)
	}
}

func TestInfer_AllZeroTimingsTreatedAsAbsent(t *testing.T) {
	// A server that emits the field but fills it with zeros carries no information;
	// reporting it as present would make the router trust a meaningless split.
	usage := inferTo(t, false, `{
		"choices":[{"message":{"content":"hi"},"finish_reason":"stop"}],
		"usage":{"prompt_tokens":10,"completion_tokens":5},
		"timings":{"prompt_n":0,"prompt_ms":0,"predicted_n":0,"predicted_ms":0}
	}`)
	if usage.Timings != nil {
		t.Fatalf("all-zero timings reported as present: %+v", usage.Timings)
	}
}

func TestInfer_TimingsWithoutUsageAreDropped(t *testing.T) {
	// Timings present, no `usage` object. The timings are discarded rather than
	// synthesising a zero-token carrier: downstream, a nil usage is the signal that
	// the backend reported no token counts, and a stand-in would both publish an
	// empty usage object to the caller and book a zero-token request into the usage
	// table. Preserving that signal matters more than the lost measurement, which
	// only arises on a truncated stream.
	usage := inferTo(t, false, `{
		"choices":[{"message":{"content":"hi"},"finish_reason":"stop"}],
		"timings":{"prompt_n":50,"prompt_ms":100,"predicted_n":10,"predicted_ms":200}
	}`)
	if usage != nil {
		t.Fatalf("a usage object was synthesised to carry timings: %+v", usage)
	}
}

func TestWithParams_AddsButNeverOverrides(t *testing.T) {
	body := inferRequest{Model: "m", ChatTemplate: "worker-template", CachePrompt: true}
	data, err := withParams(body, map[string]json.RawMessage{
		"response_format": json.RawMessage(`{"type":"json_object"}`),
		"chat_template":   json.RawMessage(`"caller-template"`),
		"cache_prompt":    json.RawMessage(`false`),
	})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	if string(m["response_format"]) != `{"type":"json_object"}` {
		t.Errorf("response_format = %s", m["response_format"])
	}
	if string(m["chat_template"]) != `"worker-template"` || string(m["cache_prompt"]) != `true` {
		t.Errorf("worker settings overridden: chat_template=%s cache_prompt=%s", m["chat_template"], m["cache_prompt"])
	}
}

// The shapes below are what each server answers, trimmed of fields not read.
func TestProbeContextSize(t *testing.T) {
	const llamaProps = `{"default_generation_settings":{"params":{"seed":4294967295,"temperature":0.8},"n_ctx":32768},
		"total_slots":4,"model_alias":"qwen3","model_path":"/m/qwen3.gguf",
		"modalities":{"vision":true,"video":false,"audio":false},"chat_template":"{{ messages }}","is_sleeping":false}`
	const llamaModels = `{"object":"list","data":[{"id":"qwen3","object":"model","created":1,"owned_by":"llamacpp",
		"meta":{"vocab_type":2,"n_vocab":151936,"n_ctx":32768,"n_ctx_train":262144,"n_embd":2048}}]}`
	cases := []struct {
		name, props, models string
		propsCtx            int
		entry               ModelEntry
	}{
		{"llama.cpp", llamaProps, llamaModels, 32768, ModelEntry{ID: "qwen3", NCtx: 32768, NCtxTrain: 262144}},
		{"top-level fields", `{"n_ctx":8192,"total_slots":4}`, llamaModels, 8192, ModelEntry{ID: "qwen3", NCtx: 32768, NCtxTrain: 262144}},
		{"vLLM", "", `{"data":[{"id":"q","object":"model","max_model_len":40960}]}`, 0, ModelEntry{ID: "q", NCtx: 40960}},
		{"MLX", "", `{"object":"list","data":[{"id":"mlx-community/q","object":"model","created":1}]}`, 0, ModelEntry{ID: "mlx-community/q"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/props" && tc.props != "":
					io.WriteString(w, tc.props)
				case r.URL.Path == "/v1/models":
					io.WriteString(w, tc.models)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			// A trailing slash or /v1 on the endpoint must not matter.
			for _, suffix := range []string{"", "/", "/v1"} {
				c := New(srv.URL+suffix, nil)
				props, err := c.ProbeProps(context.Background())
				if err != nil || props.NCtx != tc.propsCtx {
					t.Errorf("%q: props n_ctx = %d, %v, want %d", suffix, props.NCtx, err, tc.propsCtx)
				}
				if tc.props != "" && props.TotalSlots != 4 {
					t.Errorf("%q: total_slots = %d", suffix, props.TotalSlots)
				}
				models, ok := c.ProbeModels(context.Background())
				if !ok || len(models) != 1 || models[0] != tc.entry {
					t.Errorf("%q: models = %+v, want %+v", suffix, models, tc.entry)
				}
			}
		})
	}
}
