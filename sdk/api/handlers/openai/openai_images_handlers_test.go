package openai

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v6/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v6/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v6/sdk/config"
	"github.com/tidwall/gjson"
)

type imagesFanoutExecutor struct {
	mu           sync.Mutex
	calls        int
	payloads     [][]byte
	sourceFormat string
}

func (e *imagesFanoutExecutor) Identifier() string { return "codex" }

func (e *imagesFanoutExecutor) Execute(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, errors.New("not implemented")
}

func (e *imagesFanoutExecutor) ExecuteStream(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	e.mu.Lock()
	e.calls++
	call := e.calls
	e.payloads = append(e.payloads, append([]byte(nil), req.Payload...))
	e.sourceFormat = opts.SourceFormat.String()
	e.mu.Unlock()

	payload := fmt.Sprintf(`data: {"type":"response.completed","response":{"created_at":1700000000,"output":[{"type":"image_generation_call","result":"img-%d","output_format":"png","size":"1024x1024","quality":"high","revised_prompt":"prompt-%d"}],"tool_usage":{"image_gen":{"input_tokens":1,"output_tokens":2,"total_tokens":3,"input_tokens_details":{"text_tokens":1,"image_tokens":0},"output_tokens_details":{"image_tokens":2}}}}}`+"\n\n", call, call)
	ch := make(chan coreexecutor.StreamChunk, 1)
	ch <- coreexecutor.StreamChunk{Payload: []byte(payload)}
	close(ch)

	return &coreexecutor.StreamResult{
		Headers: http.Header{"X-Test-Upstream": {strconv.Itoa(call)}},
		Chunks:  ch,
	}, nil
}

func (e *imagesFanoutExecutor) Refresh(ctx context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *imagesFanoutExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, errors.New("not implemented")
}

func (e *imagesFanoutExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

func (e *imagesFanoutExecutor) Calls() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls
}

func (e *imagesFanoutExecutor) Payloads() [][]byte {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([][]byte, len(e.payloads))
	for i := range e.payloads {
		out[i] = append([]byte(nil), e.payloads[i]...)
	}
	return out
}

func (e *imagesFanoutExecutor) SourceFormat() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.sourceFormat
}

func newImagesTestRouter(t *testing.T, executor *imagesFanoutExecutor) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)

	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)

	auth := &coreauth.Auth{ID: "images-auth", Provider: executor.Identifier(), Status: coreauth.StatusActive}
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatalf("Register auth: %v", err)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: defaultImagesMainModel}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	h := NewOpenAIAPIHandler(base)
	router := gin.New()
	router.POST("/v1/images/generations", h.ImagesGenerations)
	return router
}

func TestImagesGenerationsFansOutN(t *testing.T) {
	executor := &imagesFanoutExecutor{}
	router := newImagesTestRouter(t, executor)

	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"prompt":"draw variants","model":"gpt-image-2","n":3,"size":"1024x1024"}`))
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)

	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", resp.Code, http.StatusOK, resp.Body.String())
	}
	if executor.Calls() != 3 {
		t.Fatalf("executor calls = %d, want 3", executor.Calls())
	}
	if executor.SourceFormat() != "openai-response" {
		t.Fatalf("source format = %q, want openai-response", executor.SourceFormat())
	}

	body := resp.Body.String()
	if got := gjson.Get(body, "data.#").Int(); got != 3 {
		t.Fatalf("data length = %d, want 3; body=%s", got, body)
	}
	for i := 0; i < 3; i++ {
		want := fmt.Sprintf("img-%d", i+1)
		if got := gjson.Get(body, fmt.Sprintf("data.%d.b64_json", i)).String(); got != want {
			t.Fatalf("data.%d.b64_json = %q, want %q; body=%s", i, got, want, body)
		}
	}
	if got := gjson.Get(body, "usage.total_tokens").Int(); got != 9 {
		t.Fatalf("usage.total_tokens = %d, want 9; body=%s", got, body)
	}
	if got := gjson.Get(body, "usage.input_tokens").Int(); got != 3 {
		t.Fatalf("usage.input_tokens = %d, want 3; body=%s", got, body)
	}
	if got := gjson.Get(body, "usage.output_tokens_details.image_tokens").Int(); got != 6 {
		t.Fatalf("usage.output_tokens_details.image_tokens = %d, want 6; body=%s", got, body)
	}

	for _, payload := range executor.Payloads() {
		if gjson.GetBytes(payload, "tools.0.n").Exists() {
			t.Fatalf("responses tool payload must not forward n directly: %s", string(payload))
		}
		if got := gjson.GetBytes(payload, "tools.0.model").String(); got != "gpt-image-2" {
			t.Fatalf("tool model = %q, want gpt-image-2; payload=%s", got, string(payload))
		}
	}
}

func TestImagesGenerationsRejectsInvalidN(t *testing.T) {
	for _, body := range []string{
		`{"prompt":"draw","n":0}`,
		`{"prompt":"draw","n":11}`,
		`{"prompt":"draw","n":1.5}`,
		`{"prompt":"draw","n":"2"}`,
	} {
		t.Run(body, func(t *testing.T) {
			executor := &imagesFanoutExecutor{}
			router := newImagesTestRouter(t, executor)

			req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			resp := httptest.NewRecorder()
			router.ServeHTTP(resp, req)

			if resp.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d; body=%s", resp.Code, http.StatusBadRequest, resp.Body.String())
			}
			if executor.Calls() != 0 {
				t.Fatalf("executor calls = %d, want 0", executor.Calls())
			}
		})
	}
}

func TestImagesGenerationsRejectsStreamN(t *testing.T) {
	executor := &imagesFanoutExecutor{}
	router := newImagesTestRouter(t, executor)

	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"prompt":"draw","n":2,"stream":true}`))
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)

	if resp.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body=%s", resp.Code, http.StatusBadRequest, resp.Body.String())
	}
	if executor.Calls() != 0 {
		t.Fatalf("executor calls = %d, want 0", executor.Calls())
	}
}
