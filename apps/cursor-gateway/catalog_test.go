package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testModelData = `{
  "openai":{"models":{
    "test-model":{"reasoning_options":[{"type":"effort","values":["low","high","future-effort"]}],"modalities":{"input":["text","image"],"output":["text"]},"limit":{"context":1200,"output":300}},
    "other-openai-model":{},
    "unowned-model":{"reasoning_options":[{"type":"effort","values":["none"]}]}
  }},
  "anthropic":{"models":{"budget-model":{"reasoning_options":[{"type":"budget_tokens","min":1024}],"limit":{"context":2400}}}},
  "xai":{"models":{"grok-model":{"reasoning_options":[{"type":"effort","values":["medium","xhigh"]}],"limit":{"context":4800}}}},
  "google":{"models":{"gemini-model":{"reasoning_options":[{"type":"effort","values":["minimal","high"]}],"modalities":{"input":["text","image"]},"limit":{"context":9600,"output":600}}}}
}`

func setModelsDev(t *testing.T, s *Server, data string) {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(data))
	}))
	t.Cleanup(upstream.Close)
	s.catalog = newModelCatalog(upstream.Client(), "")
	s.catalog.endpoint = upstream.URL
}

func TestModelsDevLookupMatchesPathQualifiedIDsAfterExactMatches(t *testing.T) {
	var data modelsDevData
	if err := json.Unmarshal([]byte(`{
		"primary":{"models":{
			"google/gemma-4-31b-it":{"canonical_model_id":"google/gemma-4-31b-it","limit":{"context":31000}},
			"vendor/nested/path-model":{"canonical_model_id":"anthropic/path-model","limit":{"context":21000}},
			"vendor/exact-first":{"limit":{"context":1000}}
		}},
		"secondary":{"models":{
			"bare-model":{"canonical_model_id":"xai/bare-model","limit":{"context":41000}},
			"exact-first":{"canonical_model_id":"openai/exact-first","limit":{"context":33000}}
		}}
	}`), &data); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		id      string
		context int
		author  string
	}{
		{"gemma-4-31b-it", 31000, "google"},
		{"google/gemma-4-31b-it", 31000, "google"},
		{"primary/google/gemma-4-31b-it", 31000, "google"},
		{"other/path/gemma-4-31b-it", 31000, "google"},
		{"path-model", 21000, "anthropic"},
		{"other/path-model", 21000, "anthropic"},
		{"other/path/bare-model", 41000, "xai"},
		{"exact-first", 33000, "openai"},
		{"secondary/exact-first", 33000, "openai"},
		{"gemma-4-31b-it-fast", 0, ""},
		{"gemma-4-31b", 0, ""},
		{"my-gemma-4-31b-it", 0, ""},
		{"Gemma-4-31b-it", 0, ""},
	} {
		t.Run(test.id, func(t *testing.T) {
			spec, author := data.lookup(test.id, []string{"primary", "secondary"})
			if spec.Limit.Context != test.context || author != test.author {
				t.Fatalf("lookup(%q) = context %d, author %q, want context %d, author %q", test.id, spec.Limit.Context, author, test.context, test.author)
			}
		})
	}
}

func TestCatalogUsesProviderEffortEnumsAndDefaultLevelsWithoutExpandingPermissions(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(testModelData))
	}))
	defer upstream.Close()
	c := newModelCatalog(upstream.Client(), "")
	c.endpoint = upstream.URL
	if models := c.models(context.Background(), Account{}, false); len(models) != 0 || calls.Load() != 0 {
		t.Fatal("an account without selected keys fetched or received models")
	}
	a := Account{Bindings: []Binding{
		{Provider: "sub-grok", Models: []string{"grok-model"}},
		{Provider: "sub-openai", Models: []string{"openai/test-model", "missing-model"}},
		{Provider: "sub-claude", Models: []string{"budget-model"}},
		{Provider: "sub-gemini", Models: []string{"gemini-model", "google/gemini-model"}},
	}}
	want := []Model{
		{ID: "budget-model", Provider: "sub-claude", Efforts: []string{"low", "medium", "high"}, EffortSource: "default", ContextWindow: 2400},
		{ID: "gemini-model", Provider: "sub-gemini", Efforts: []string{"minimal", "high"}, EffortSource: "models.dev", ContextWindow: 9600, MaxOutputTokens: 600, SupportsVision: true},
		{ID: "google/gemini-model", Provider: "sub-gemini", Efforts: []string{"minimal", "high"}, EffortSource: "models.dev", ContextWindow: 9600, MaxOutputTokens: 600, SupportsVision: true},
		{ID: "grok-model", Provider: "sub-grok", Efforts: []string{"medium", "xhigh"}, EffortSource: "models.dev", ContextWindow: 4800},
		{ID: "missing-model", Provider: "sub-openai", Efforts: []string{"low", "medium", "high"}, EffortSource: "default"},
		{ID: "openai/test-model", Provider: "sub-openai", IsOpenAI: true, Efforts: []string{"low", "high", "future-effort"}, EffortSource: "models.dev", ContextWindow: 1200, MaxOutputTokens: 300, SupportsVision: true},
	}
	got := c.models(context.Background(), a, false)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("model metadata differs from its sources\ngot %#v\nwant %#v", got, want)
	}
	got[len(got)-1].Efforts[0] = "mutated"
	if !reflect.DeepEqual(c.models(context.Background(), a, false), want) || calls.Load() != 1 {
		t.Fatal("catalog was mutated by a caller or downloaded for every request")
	}
}

func TestCatalogFiltersSpecializedModelsByTypeAndOutput(t *testing.T) {
	for _, test := range []struct {
		name string
		spec string
		want bool
	}{
		{"text", `{"modalities":{"output":["text"]}}`, true},
		{"chat", `{"type":"chat","modalities":{"output":["text"]}}`, true},
		{"vision", `{"modalities":{"input":["text","image"],"output":["text"]}}`, true},
		{"audio input", `{"modalities":{"input":["text","audio"],"output":["text"]}}`, true},
		{"legacy metadata", `{}`, true},
		{"text and image output", `{"modalities":{"output":["text","image"]}}`, false},
		{"text and audio output", `{"type":"chat","modalities":{"output":["text","audio"]}}`, false},
		{"audio output", `{"modalities":{"output":["audio"]}}`, false},
		{"image", `{"type":"image","modalities":{"output":["text"]}}`, false},
		{"embedding", `{"type":"embedding","modalities":{"output":["text"]}}`, false},
		{"speech", `{"type":"speech"}`, false},
		{"transcription", `{"type":"transcription","modalities":{"output":["text"]}}`, false},
		{"realtime", `{"type":"realtime","modalities":{"output":["text"]}}`, false},
		{"video", `{"type":"video"}`, false},
		{"reranking", `{"type":"reranking"}`, false},
		{"other specialized type", `{"type":"specialized"}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"provider":{"models":{"test-model":` + test.spec + `}}}`))
			}))
			defer upstream.Close()
			catalog := newModelCatalog(upstream.Client(), "")
			catalog.endpoint = upstream.URL
			models := catalog.models(context.Background(), Account{Bindings: []Binding{{Provider: "sub-openai", Models: []string{"test-model"}}}}, false)
			if (len(models) == 1) != test.want || len(models) > 1 {
				t.Fatalf("model availability = %#v, want included = %t", models, test.want)
			}
		})
	}
}

func TestCatalogIdentifiesModelAuthorsAcrossCompatibleProviders(t *testing.T) {
	s := testServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) })
	setModelsDev(t, s, `{
		"openai":{"models":{
			"reasoning-model":{"reasoning":true,"reasoning_options":[{"type":"effort","values":["low","xhigh","future-effort"]}]},
			"image-model":{"type":"image","reasoning":true,"reasoning_options":[{"type":"effort","values":["xhigh"]}]},
			"plain-model":{"reasoning":false}
		}},
		"xai":{"models":{"grok-compatible":{"canonical_model_id":"xai/grok-compatible","reasoning_options":[{"type":"effort","values":["high"]}],"limit":{"context":4800}}}},
		"proxy":{"models":{"hosted-alias":{"canonical_model_id":"openai/reasoning-model","reasoning_options":[{"type":"effort","values":["low","xhigh"]}]},"gpt-other-author":{"canonical_model_id":"another-lab/gpt-other-author"}}}
	}`)
	a := Account{Bindings: []Binding{{Provider: "sub-openai", Models: []string{"reasoning-model", "image-model", "plain-model", "grok-compatible", "hosted-alias", "gpt-unlisted", "gpt-other-author", "unknown-compatible"}}}}
	models := s.catalog.models(context.Background(), a, false)
	want := map[string]bool{
		"reasoning-model": true, "plain-model": true,
		"grok-compatible": false, "hosted-alias": true,
		"gpt-unlisted": true, "gpt-other-author": false, "unknown-compatible": false,
	}
	for _, model := range models {
		openAI, ok := want[model.ID]
		if !ok || model.IsOpenAI != openAI || model.Provider != "sub-openai" {
			t.Fatalf("model identity incorrectly used the API format: %#v", model)
		}
		if model.ID == "plain-model" && len(model.Efforts) != 0 {
			t.Fatal("a non-reasoning OpenAI model received effort options")
		}
		if model.ID == "grok-compatible" && (model.ContextWindow != 4800 || !reflect.DeepEqual(model.Efforts, []string{"high"})) {
			t.Fatal("compatible API routing selected another author's model metadata")
		}
	}
	if len(models) != len(want) {
		t.Fatal("author detection changed the available model list")
	}
}

func TestCatalogLimitsContextToFirstPricingTierOnlyWhenEnabled(t *testing.T) {
	data := `{"openai":{"models":{
		"tiered-model":{"limit":{"context":10000},"cost":{"tiers":[{"tier":{"type":"context","size":6000}},{"tier":{"type":"tokens","size":50}},{"tier":{"type":"context","size":2000}}]}},
		"short-model":{"limit":{"context":1000},"cost":{"tiers":[{"tier":{"type":"context","size":2000}}]}},
		"flat-model":{"limit":{"context":8000}},
		"invalid-tier-model":{"limit":{"context":7000},"cost":{"tiers":[{"tier":{"type":"context","size":0}},{"tier":{"type":"context","size":-100}}]}}
	}}}`
	a := Account{Bindings: []Binding{{Provider: "sub-openai", Models: []string{"tiered-model", "short-model", "flat-model", "invalid-tier-model"}}}}
	for _, enabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "disabled", true: "enabled"}[enabled], func(t *testing.T) {
			s := testServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) })
			setModelsDev(t, s, data)
			models := s.catalog.models(context.Background(), a, enabled)
			want := []int{8000, 7000, 1000, 10000}
			if len(models) != len(want) {
				t.Fatal("context policy changed the available model list")
			}
			if enabled {
				want[3] = 2000
			}
			for i, model := range models {
				if model.ContextWindow != want[i] {
					t.Fatalf("%s context = %d, want %d", model.ID, model.ContextWindow, want[i])
				}
			}
		})
	}
}

func TestCatalogColdFailureUsesDefaultLevelsAndRetriesLater(t *testing.T) {
	for _, response := range []struct {
		name   string
		status int
		body   string
	}{{"unavailable", 503, ""}, {"invalid", 200, "{"}, {"empty", 200, "{}"}} {
		t.Run(response.name, func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(response.status)
				_, _ = w.Write([]byte(response.body))
			}))
			defer upstream.Close()
			c := newModelCatalog(upstream.Client(), "")
			c.endpoint = upstream.URL
			a := Account{Bindings: []Binding{{Provider: "sub-openai", Models: []string{"test-model"}}}}
			want := []Model{{ID: "test-model", Provider: "sub-openai", Efforts: []string{"low", "medium", "high"}, EffortSource: "default"}}
			for range 2 {
				if got := c.models(context.Background(), a, false); !reflect.DeepEqual(got, want) {
					t.Fatal("missing source data prevented the default reasoning selector")
				}
			}
			if calls.Load() != 3 {
				t.Fatal("a failed sync must stop after its initial attempt and two retries")
			}
			c.attemptedAt = time.Now().Add(-2 * time.Hour)
			_ = c.models(context.Background(), a, false)
			if calls.Load() != 3 {
				t.Fatal("a failed sync was retried before the next three-hour interval")
			}
			c.attemptedAt = time.Now().Add(-3*time.Hour - time.Minute)
			_ = c.models(context.Background(), a, false)
			if calls.Load() != 6 {
				t.Fatal("failed catalog download was never retried")
			}
		})
	}
}

func TestCatalogCacheSurvivesRestartAndKeepsStaleDataWhenRefreshFails(t *testing.T) {
	var calls atomic.Int32
	var unavailable atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if unavailable.Load() {
			w.WriteHeader(503)
			return
		}
		_, _ = w.Write([]byte(testModelData))
	}))
	defer upstream.Close()
	dir := t.TempDir()
	c := newModelCatalog(upstream.Client(), dir)
	c.endpoint = upstream.URL
	a := Account{Bindings: []Binding{{Provider: "sub-openai", Models: []string{"test-model"}}}}
	want := c.models(context.Background(), a, false)
	if want[0].EffortSource != "models.dev" {
		t.Fatal("initial catalog download failed")
	}
	cachePath := filepath.Join(dir, "models-dev.json")
	if _, err := os.Stat(cachePath); err != nil {
		t.Fatal(err)
	}
	unavailable.Store(true)
	restarted := newModelCatalog(upstream.Client(), dir)
	restarted.endpoint = upstream.URL
	if !reflect.DeepEqual(restarted.models(context.Background(), a, false), want) || calls.Load() != 1 {
		t.Fatal("fresh persisted metadata was discarded on restart")
	}
	stale := time.Now().Add(-3*time.Hour - time.Minute)
	if err := os.Chtimes(cachePath, stale, stale); err != nil {
		t.Fatal(err)
	}
	staleCatalog := newModelCatalog(upstream.Client(), dir)
	staleCatalog.endpoint = upstream.URL
	if !reflect.DeepEqual(staleCatalog.models(context.Background(), a, false), want) || calls.Load() != 4 {
		t.Fatal("stale metadata was discarded or not refreshed")
	}
	unavailable.Store(false)
	staleCatalog.attemptedAt = stale
	_ = staleCatalog.models(context.Background(), a, false)
	_ = staleCatalog.models(context.Background(), a, false)
	if calls.Load() != 5 {
		t.Fatal("a recovered catalog did not resume normal caching")
	}
}

func TestCatalogSuccessfulRetryStopsRemainingAttempts(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		_, _ = w.Write([]byte(testModelData))
	}))
	defer upstream.Close()
	c := newModelCatalog(upstream.Client(), "")
	c.endpoint = upstream.URL
	a := Account{Bindings: []Binding{{Provider: "sub-openai", Models: []string{"test-model"}}}}
	if models := c.models(context.Background(), a, false); models[0].EffortSource != "models.dev" || calls.Load() != 2 {
		t.Fatal("a recovered download did not stop retrying")
	}
	_ = c.models(context.Background(), a, false)
	if calls.Load() != 2 {
		t.Fatal("successful retry was not cached")
	}
}

func TestCatalogBackgroundSyncRunsWithoutUserRequestsAndStopsOnCancellation(t *testing.T) {
	requested := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested <- struct{}{}
		_, _ = w.Write([]byte(testModelData))
	}))
	defer upstream.Close()
	c := newModelCatalog(upstream.Client(), "")
	c.endpoint = upstream.URL
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan struct{})
	go func() {
		c.run(ctx)
		close(stopped)
	}()
	select {
	case <-requested:
	case <-time.After(time.Second):
		t.Fatal("background worker waited for an inference request before syncing")
	}
	a := Account{Bindings: []Binding{{Provider: "sub-openai", Models: []string{"test-model"}}}}
	if c.models(context.Background(), a, false)[0].EffortSource != "models.dev" {
		t.Fatal("background sync did not update request metadata")
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("background worker did not stop on shutdown")
	}
}

func TestCatalogConcurrentRequestsShareOneSnapshot(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(testModelData))
	}))
	defer upstream.Close()
	c := newModelCatalog(upstream.Client(), "")
	c.endpoint = upstream.URL
	a := Account{Bindings: []Binding{{Provider: "sub-openai", Models: []string{"test-model"}}}}
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			if models := c.models(context.Background(), a, false); len(models) != 1 || models[0].EffortSource != "models.dev" {
				t.Error("concurrent request lost model capabilities")
			}
		})
	}
	workers.Wait()
	if calls.Load() != 1 {
		t.Fatal("concurrent requests downloaded the same catalog repeatedly")
	}
}
