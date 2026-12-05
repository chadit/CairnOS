package builtins_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/chadit/CairnOS/internal/nettest"
	"github.com/chadit/CairnOS/internal/runner/builtins"
	"github.com/chadit/CairnOS/pkg/runner"
)

func TestOpenAIEmbedderPostsAndDecodes(t *testing.T) {
	t.Parallel()

	var gotPath, gotModel, gotInput string

	server := nettest.New(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path

		var req struct {
			Model string `json:"model"`
			Input string `json:"input"`
		}

		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode embeddings request: %v", err)
		}

		gotModel, gotInput = req.Model, req.Input

		w.Header().Set("Content-Type", mediaJSON)
		writeBody(t, w, `{"data":[{"embedding":[0.1,0.2,0.3]}]}`)
	}))

	// An empty model falls back to the default, proving the fallback is wired.
	embedder := builtins.NewOpenAIEmbedder("", server.URL, server.Client(), keyEnv(builtins.OpenAIKeyEnv, testAPIKey))

	vec, err := embedder.Embed(t.Context(), "vectorize me")
	if err != nil {
		t.Fatalf("embed: %v", err)
	}

	if gotPath != "/embeddings" {
		t.Fatalf("path = %q, want /embeddings", gotPath)
	}

	if gotModel != "text-embedding-3-small" {
		t.Fatalf("model = %q, want the default", gotModel)
	}

	if gotInput != "vectorize me" {
		t.Fatalf("input = %q, want the text passed to Embed", gotInput)
	}

	want := []float64{0.1, 0.2, 0.3}
	if len(vec) != len(want) {
		t.Fatalf("vector = %v, want %v", vec, want)
	}

	for idx := range want {
		if vec[idx] != want[idx] {
			t.Fatalf("vector[%d] = %v, want %v", idx, vec[idx], want[idx])
		}
	}
}

func TestOpenAIEmbedderEmptyVectorIsError(t *testing.T) {
	t.Parallel()

	server := nettest.New(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeBody(t, w, `{"data":[]}`)
	}))

	embedder := builtins.NewOpenAIEmbedder("text-embedding-3-large", server.URL, server.Client(), keyEnv(builtins.OpenAIKeyEnv, testAPIKey))

	if _, err := embedder.Embed(t.Context(), "x"); err == nil {
		t.Fatal("an embeddings response with no vector must be an error")
	}
}

// TestOpenAIEmbedderReadFailureSaysEmbeddings covers a response whose body ends
// early while the caller's context is live. It is the transient
// openai.embeddings.read, and its message names the embeddings response.
func TestOpenAIEmbedderReadFailureSaysEmbeddings(t *testing.T) {
	t.Parallel()

	server := nettest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// A declared length the body never reaches ends the read early.
		w.Header().Set("Content-Length", strconv.Itoa(maxEmbeddingStub))
		w.WriteHeader(http.StatusOK)
		writeBody(t, w, `{"data":`)
	}))

	embedder := builtins.NewOpenAIEmbedder("", server.URL, &http.Client{Transport: server.Transport()}, keyEnv(builtins.OpenAIKeyEnv, testAPIKey))

	_, err := embedder.Embed(t.Context(), "vectorize me")

	classified := classifiedError(t, err)
	if classified.Class != runner.ClassTransient || classified.Code != "openai.embeddings.read" {
		t.Fatalf("class/code = %v/%q, want transient openai.embeddings.read", classified.Class, classified.Code)
	}

	// The wording names which body failed, which errors.Is cannot answer.
	if message := classified.Message; !strings.HasPrefix(message, "read embeddings response: ") {
		t.Fatalf("message = %q, want it to start with %q", message, "read embeddings response: ")
	}
}

// TestOpenAIEmbedderStoppedReadSaysEmbeddings covers the same body read when
// the caller's cancel or deadline ends it. It is a caller stop, and its message
// names the embeddings response the way the failed read does, so one read keeps
// one name on both paths.
func TestOpenAIEmbedderStoppedReadSaysEmbeddings(t *testing.T) {
	t.Parallel()

	for _, tt := range stopCases() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			arrived := make(chan struct{}, oneShotBufferSize)
			client, url := stallBodyClient(t, arrived)
			embedder := builtins.NewOpenAIEmbedder("", url, client, keyEnv(builtins.OpenAIKeyEnv, testAPIKey))

			err := stopStalledCall(t, tt.cause, arrived, func(ctx context.Context) error {
				_, embedErr := embedder.Embed(ctx, echoInput)

				return embedErr
			})

			requireCallerStop(t, err, tt.cause)

			// The wording names which body was being read, which errors.Is
			// cannot answer.
			if text := err.Error(); !strings.HasPrefix(text, "read embeddings response: ") {
				t.Fatalf("error = %q, want it to start with %q", text, "read embeddings response: ")
			}
		})
	}
}

// maxEmbeddingStub is the Content-Length the early-ending response declares,
// larger than the body it writes.
const maxEmbeddingStub = 1024
