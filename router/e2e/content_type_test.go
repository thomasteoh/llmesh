package e2e

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"llmesh/pkg/types"
	"llmesh/router/internal/admin"
)

// What a request is checked as must not depend on how it is labelled. In
// another gateway a Content-Type of "Multipart/Form-data" made the checks read
// an empty form while the handler read the JSON.
func TestE2E_ContentTypeChangesNoCheck(t *testing.T) {
	s := setupTestStack(t)
	jobs := make(chan types.InferenceRequest, 256)
	nativeWorker(t, s, "good", true, true, jobs)
	scoped := "sk-scoped-" + genRandomKey(12)
	if err := s.State.AddAPIKey(admin.APIKey{Label: "scoped", Owner: "tester", KeyHash: admin.HashSecret(scoped), Priority: "normal",
		CreatedAt: time.Now().UTC(), Scope: admin.KeyScope{Models: []string{"good"}}}); err != nil {
		t.Fatal(err)
	}
	nativeWorker(t, s, "forbidden", true, true, jobs)

	body := func(path, model, extra string) string {
		if path == "/v1/responses" {
			return fmt.Sprintf(`{"model":%q,"input":"hi"%s}`, model, extra)
		}
		return fmt.Sprintf(`{"model":%q,"max_tokens":5,"messages":[{"role":"user","content":"hi"}]%s}`, model, extra)
	}
	headers := map[string]http.Header{
		"json":              {"Content-Type": {"application/json"}},
		"none":              {},
		"mixed-case json":   {"Content-Type": {"Application/JSON"}},
		"odd header name":   {"cOnTeNt-TyPe": {"application/json"}},
		"Multipart":         {"Content-Type": {"Multipart/Form-data; boundary=x"}},
		"multipart":         {"Content-Type": {"multipart/form-data; boundary=x"}},
		"mixed-case form":   {"Content-Type": {"Application/X-WWW-Form-Urlencoded"}},
		"form":              {"Content-Type": {"application/x-www-form-urlencoded"}},
		"text":              {"Content-Type": {"text/plain"}},
		"charset":           {"Content-Type": {"application/json; charset=utf-16"}},
		"garbage":           {"Content-Type": {";;=/,"}},
		"two":               {"Content-Type": {"application/json", "Multipart/Form-data; boundary=x"}},
		"claims to be gzip": {"Content-Type": {"application/json"}, "Content-Encoding": {"gzip"}},
	}
	for _, path := range []string{"/v1/chat/completions", "/v1/messages", "/v1/responses", "/v1/messages/count_tokens"} {
		for name, c := range map[string]struct {
			key, body string
			status    int
		}{
			"allowed":         {scoped, body(path, "good", ""), 200},
			"no key":          {"", body(path, "good", ""), 401},
			"wrong key":       {"sk-wrong", body(path, "good", ""), 401},
			"forbidden model": {scoped, body(path, "forbidden", ""), 403},
			"wrong type":      {scoped, body(path, "good", `,"stream":7`), 400},
			"ambiguous":       {scoped, body(path, "forbidden", `,"Model":"good"`), 400},
			"form body":       {scoped, "--x\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\ngood\r\n--x--\r\n", 400},
		} {
			for label, h := range headers {
				req, _ := http.NewRequest(http.MethodPost, s.URL+path, strings.NewReader(c.body))
				for k, v := range h {
					req.Header[k] = v
				}
				if c.key != "" {
					req.Header.Set("Authorization", "Bearer "+c.key)
				}
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				b, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != c.status {
					t.Errorf("%s, %s, %s: status %d, want %d: %s", path, name, label, resp.StatusCode, c.status, b)
				}
				// Exactly the allowed requests reach a worker.
				if want := c.status == 200 && !strings.HasSuffix(path, "count_tokens"); want != (len(jobs) == 1) {
					t.Errorf("%s, %s, %s: %d jobs sent, want sent = %v", path, name, label, len(jobs), want)
				}
				for len(jobs) > 0 {
					if job := <-jobs; job.Model != "good" {
						t.Errorf("%s, %s, %s: ran on %q", path, name, label, job.Model)
					}
				}
			}
		}
	}
}

// A part of a message goes to the worker as sent, so it must not read one way
// to the router's image and length checks and another to the backend.
func TestE2E_MessagePartsCannotHideFromChecks(t *testing.T) {
	s := setupTestStack(t)
	jobs := make(chan types.InferenceRequest, 4)
	connectMockClient(t, s.URL, s.ClientToken, []types.ModelInfo{{Name: "m", ContextSize: 100, Modalities: []string{}}})
	waitForModel(t, s.URL, s.APIKey, "m")
	for name, part := range map[string]string{
		"image as text": `{"type":"image_url","Type":"text","image_url":{"url":"http://x/a.png"}}`,
		"long text":     `{"type":"text","text":"` + strings.Repeat("word ", 500) + `","Text":"x"}`,
		"twice":         `{"type":"image_url","type":"text","image_url":{"url":"http://x/a.png"}}`,
	} {
		resp, err := apiPost(s.URL+"/v1/chat/completions", s.APIKey, []byte(`{"model":"m","messages":[{"role":"user","content":[`+part+`]}]}`))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 400 || !strings.Contains(string(b), "messages[0].content[0]") || len(jobs) != 0 {
			t.Errorf("%s: %d %s; want a 400 that says where", name, resp.StatusCode, b)
		}
	}
}
