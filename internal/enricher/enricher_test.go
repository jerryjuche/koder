package enricher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jerryjuche/koder/internal/config"
	"github.com/jerryjuche/koder/internal/store"
)

// fakeProvider is a scriptable enrichmentProvider for unit tests.
type fakeProvider struct {
	out    string
	err    error
	system string
	user   string
}

func (f *fakeProvider) Name() string { return "fake" }
func (f *fakeProvider) GenerateContent(_ context.Context, systemPrompt, userPrompt string) (string, error) {
	f.system = systemPrompt
	f.user = userPrompt
	return f.out, f.err
}

func (f *fakeProvider) GenerateContentStream(_ context.Context, systemPrompt, userPrompt string, onDelta func(string) error) error {
	f.system = systemPrompt
	f.user = userPrompt
	if f.err != nil {
		return f.err
	}
	if onDelta != nil && f.out != "" {
		return onDelta(f.out)
	}
	return nil
}

func TestToSnakeCase(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"", ""},
		{"A", "a"},
		{"FishAndChips", "fish_and_chips"},
		{"PrintDigits", "print_digits"},
		{"isPrime", "is_prime"},
		{"IsPrime", "is_prime"},
		{"ValidateAge", "validate_age"},
		{"NumberToString", "number_to_string"},
		{"ABCD", "a_b_c_d"},
		{"a", "a"},
	}

	for _, tc := range tests {
		got := toSnakeCase(tc.input)
		if got != tc.want {
			t.Errorf("toSnakeCase(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestToPythonType(t *testing.T) {
	tests := []struct {
		goType string
		want   string
	}{
		{"string", "str"},
		{"int", "int"},
		{"int32", "int"},
		{"int64", "int"},
		{"uint", "int"},
		{"float64", "float"},
		{"float32", "float"},
		{"bool", "bool"},
		{"byte", "int"},
		{"rune", "int"},
		{"error", "None"},
		{"[]int", "list"},
		{"[]string", "list"},
		{"[]byte", "list"},
		{"[][]int", "list"},
		{"map[string]int", "dict"},
		{"map[int]string", "dict"},
		{"*int", "int"},
		{"*string", "str"},
		{"*TreeNode", "any"},
		{"", "any"},
	}

	for _, tc := range tests {
		got := toPythonType(tc.goType)
		if got != tc.want {
			t.Errorf("toPythonType(%q) = %q, want %q", tc.goType, got, tc.want)
		}
	}
}

func TestCleanResponse(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "already clean JSON",
			input: `{"title": "test"}`,
			want:  `{"title": "test"}`,
		},
		{
			name:  "markdown fences",
			input: "```json\n{\"title\": \"test\"}\n```",
			want:  `{"title": "test"}`,
		},
		{
			name:  "leading text",
			input: "Here is the result:\n{\"title\": \"test\"}\n--- end",
			want:  `{"title": "test"}`,
		},
		{
			name:  "nested braces",
			input: `{"nested": {"inner": "value"}, "arr": [1, 2]}`,
			want:  `{"nested": {"inner": "value"}, "arr": [1, 2]}`,
		},
		{
			name:  "no braces",
			input: "just text",
			want:  "just text",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := cleanResponse(tc.input)
			if got != tc.want {
				t.Errorf("cleanResponse() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestValidateEnrichedProblem(t *testing.T) {
	validProblem := &store.Problem{
		Title:      "TestProblem",
		Statement:  "## Test\n\nInstructions",
		FuncName:   "TestFunc",
		ReturnType: "string",
		ParamTypes: []string{"int"},
		Hints:      []string{"Hint 1", "Hint 2", "Hint 3"},
		Difficulty: 1,
		XPReward:   10,
		Tags:       []string{"math"},
		LanguageVersions: map[string]store.LanguageSpec{
			"go": {FuncName: "TestFunc", ReturnType: "string", ParamTypes: []string{"int"}},
		},
	}
	validTestCases := []store.TestCase{
		{Input: []byte("1"), Expected: "result", Ordinal: 1},
		{Input: []byte("2"), Expected: "result2", Ordinal: 2},
		{Input: []byte("3"), Expected: "result3", Ordinal: 3},
		{Input: []byte("4"), Expected: "result4", Ordinal: 4},
		{Input: []byte("5"), Expected: "result5", Ordinal: 5},
	}

	t.Run("valid problem", func(t *testing.T) {
		err := validateEnrichedProblem(validProblem, validTestCases)
		if err != nil {
			t.Errorf("expected no error, got %v", err)
		}
	})

	t.Run("nil problem", func(t *testing.T) {
		err := validateEnrichedProblem(nil, validTestCases)
		if err == nil {
			t.Error("expected error for nil problem")
		}
	})

	t.Run("missing title", func(t *testing.T) {
		p := *validProblem
		p.Title = ""
		err := validateEnrichedProblem(&p, validTestCases)
		if err == nil {
			t.Error("expected error for empty title")
		}
	})

	t.Run("missing func_name", func(t *testing.T) {
		p := *validProblem
		p.FuncName = ""
		err := validateEnrichedProblem(&p, validTestCases)
		if err == nil {
			t.Error("expected error for empty func_name")
		}
	})

	t.Run("wrong hint count", func(t *testing.T) {
		p := *validProblem
		p.Hints = []string{"only one"}
		err := validateEnrichedProblem(&p, validTestCases)
		if err == nil {
			t.Error("expected error for non-3 hints")
		}
	})

	t.Run("missing language_versions", func(t *testing.T) {
		p := *validProblem
		p.LanguageVersions = nil
		err := validateEnrichedProblem(&p, validTestCases)
		if err == nil {
			t.Error("expected error for nil language_versions")
		}
	})

	t.Run("missing go entry in language_versions", func(t *testing.T) {
		p := *validProblem
		p.LanguageVersions = map[string]store.LanguageSpec{
			"python": {FuncName: "test_func", ReturnType: "str", ParamTypes: []string{"int"}},
		}
		err := validateEnrichedProblem(&p, validTestCases)
		if err == nil {
			t.Error("expected error for missing go entry")
		}
	})

	t.Run("empty go func_name in language_versions", func(t *testing.T) {
		p := *validProblem
		p.LanguageVersions = map[string]store.LanguageSpec{
			"go": {FuncName: "", ReturnType: "string", ParamTypes: []string{"int"}},
		}
		err := validateEnrichedProblem(&p, validTestCases)
		if err == nil {
			t.Error("expected error for empty go func_name")
		}
	})

	t.Run("empty test cases", func(t *testing.T) {
		err := validateEnrichedProblem(validProblem, []store.TestCase{})
		if err == nil {
			t.Error("expected error for empty test cases")
		}
	})

	t.Run("single test case (valid)", func(t *testing.T) {
		err := validateEnrichedProblem(validProblem, validTestCases[:1])
		if err != nil {
			t.Errorf("expected no error for 1 test case, got %v", err)
		}
	})

	t.Run("negative ordinal", func(t *testing.T) {
		tcs := make([]store.TestCase, len(validTestCases))
		copy(tcs, validTestCases)
		tcs[0].Ordinal = -1
		err := validateEnrichedProblem(validProblem, tcs)
		if err == nil {
			t.Error("expected error for negative ordinal")
		}
	})
}

func TestExplainSolution(t *testing.T) {
	validJSON := `{
		"summary": "Adds two integers and returns the sum.",
		"approach": "Return a + b directly.",
		"time_complexity": "O(1) — a single addition, no loops.",
		"space_complexity": "O(1) — only the result is stored.",
		"key_techniques": ["arithmetic", "early return"],
		"strengths": ["simple", "correct"],
		"improvements": ["validate overflow"]
	}`

	t.Run("parses structured explanation", func(t *testing.T) {
		e := &Enricher{cfg: &config.Config{}, provider: &fakeProvider{out: validJSON}}
		exp, err := e.ExplainSolution(context.Background(), &ExplainSolutionRequest{
			Code:     "func Sum(a, b int) int { return a + b }",
			Language: "go",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if exp.Summary == "" || exp.Approach == "" {
			t.Error("expected summary and approach to be populated")
		}
		if exp.TimeComplexity != "O(1) — a single addition, no loops." {
			t.Errorf("unexpected time_complexity: %q", exp.TimeComplexity)
		}
		if len(exp.KeyTechniques) != 2 || len(exp.Improvements) != 1 {
			t.Errorf("unexpected techniques/improvements: %v / %v", exp.KeyTechniques, exp.Improvements)
		}
	})

	t.Run("strips markdown fences", func(t *testing.T) {
		e := &Enricher{cfg: &config.Config{}, provider: &fakeProvider{out: "```json\n" + validJSON + "\n```"}}
		exp, err := e.ExplainSolution(context.Background(), &ExplainSolutionRequest{
			Code:     "func Sum(a, b int) int { return a + b }",
			Language: "go",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if exp.TimeComplexity == "" {
			t.Error("expected parsed fields despite fences")
		}
	})

	t.Run("requires code", func(t *testing.T) {
		e := &Enricher{cfg: &config.Config{}, provider: &fakeProvider{out: validJSON}}
		_, err := e.ExplainSolution(context.Background(), &ExplainSolutionRequest{Code: "  "})
		if err == nil {
			t.Error("expected error for empty code")
		}
	})

	t.Run("provider error propagates", func(t *testing.T) {
		e := &Enricher{cfg: &config.Config{}, provider: &fakeProvider{err: errors.New("upstream down")}}
		_, err := e.ExplainSolution(context.Background(), &ExplainSolutionRequest{Code: "x"})
		if err == nil {
			t.Error("expected error from provider")
		}
	})

	t.Run("unparseable response errors", func(t *testing.T) {
		e := &Enricher{cfg: &config.Config{}, provider: &fakeProvider{out: "sorry, no JSON here"}}
		_, err := e.ExplainSolution(context.Background(), &ExplainSolutionRequest{Code: "x"})
		if err == nil {
			t.Error("expected parse error")
		}
		if !errors.Is(err, ErrAIInvalidResponse) {
			t.Errorf("expected ErrAIInvalidResponse sentinel, got %v", err)
		}
	})

	t.Run("provider error classified as upstream", func(t *testing.T) {
		e := &Enricher{cfg: &config.Config{}, provider: &fakeProvider{err: errors.New("upstream down")}}
		_, err := e.ExplainSolution(context.Background(), &ExplainSolutionRequest{Code: "x"})
		if err == nil {
			t.Fatal("expected error from provider")
		}
		if !errors.Is(err, ErrAIUpstream) {
			t.Errorf("expected ErrAIUpstream sentinel, got %v", err)
		}
	})

	t.Run("missing required sections classified as validation", func(t *testing.T) {
		e := &Enricher{cfg: &config.Config{}, provider: &fakeProvider{out: `{"summary": "only a summary"}`}}
		_, err := e.ExplainSolution(context.Background(), &ExplainSolutionRequest{Code: "x"})
		if err == nil {
			t.Fatal("expected validation error")
		}
		if !errors.Is(err, ErrAIValidation) {
			t.Errorf("expected ErrAIValidation sentinel, got %v", err)
		}
	})
}

func TestExplainSolutionScores(t *testing.T) {
	scoreJSON := `{
		"summary": "Sums the slice.",
		"approach": "Iterate and accumulate.",
		"time_complexity": "O(n)",
		"space_complexity": "O(1)",
		"quality_score": 92,
		"efficiency_score": 88,
		"readability_score": 76,
		"correctness_score": 104,
		"best_practices_score": -5
	}`

	t.Run("parses and clamps scores", func(t *testing.T) {
		e := &Enricher{cfg: &config.Config{}, provider: &fakeProvider{out: scoreJSON}}
		exp, err := e.ExplainSolution(context.Background(), &ExplainSolutionRequest{Code: "x"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if exp.QualityScore != 92 || exp.EfficiencyScore != 88 || exp.ReadabilityScore != 76 {
			t.Errorf("unexpected scores: %+v", exp)
		}
		if exp.CorrectnessScore != 100 {
			t.Errorf("expected correctness clamped to 100, got %d", exp.CorrectnessScore)
		}
		if exp.BestPracticesScore != 0 {
			t.Errorf("expected best_practices clamped to 0, got %d", exp.BestPracticesScore)
		}
	})

	t.Run("missing optional arrays default to empty", func(t *testing.T) {
		minimal := `{
			"summary": "Sums the slice.",
			"approach": "Iterate and accumulate.",
			"time_complexity": "O(n)",
			"space_complexity": "O(1)"
		}`
		e := &Enricher{cfg: &config.Config{}, provider: &fakeProvider{out: minimal}}
		exp, err := e.ExplainSolution(context.Background(), &ExplainSolutionRequest{Code: "x"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if exp.KeyTechniques == nil || exp.Strengths == nil || exp.Improvements == nil {
			t.Error("expected non-nil optional arrays")
		}
		if len(exp.KeyTechniques) != 0 || len(exp.Strengths) != 0 || len(exp.Improvements) != 0 {
			t.Errorf("expected empty optional arrays, got %+v", exp)
		}
	})

	t.Run("missing scores default to zero", func(t *testing.T) {
		noScores := `{
			"summary": "Sums the slice.",
			"approach": "Iterate and accumulate.",
			"time_complexity": "O(n)",
			"space_complexity": "O(1)"
		}`
		e := &Enricher{cfg: &config.Config{}, provider: &fakeProvider{out: noScores}}
		exp, err := e.ExplainSolution(context.Background(), &ExplainSolutionRequest{Code: "x"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if exp.QualityScore != 0 || exp.EfficiencyScore != 0 ||
			exp.ReadabilityScore != 0 || exp.CorrectnessScore != 0 || exp.BestPracticesScore != 0 {
			t.Errorf("expected zero scores, got %+v", exp)
		}
	})
}

func TestExplainSolutionGrounding(t *testing.T) {
	fp := &fakeProvider{out: `{
		"summary": "s", "approach": "a",
		"time_complexity": "O(n)", "space_complexity": "O(1)"
	}`}
	e := &Enricher{cfg: &config.Config{}, provider: fp}
	_, err := e.ExplainSolution(context.Background(), &ExplainSolutionRequest{
		Code:               "func Sum(a []int) int { return 0 }",
		Language:           "go",
		ProblemTitle:       "Sum a slice",
		ProblemStatement:   "Return the sum of all integers in the slice.",
		ProblemConstraints: "1 <= len(a) <= 10^5",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, want := range []string{
		"Sum a slice",
		"Return the sum of all integers in the slice.",
		"1 <= len(a) <= 10^5",
		"func Sum(a []int) int { return 0 }",
	} {
		if !strings.Contains(fp.user, want) {
			t.Errorf("user prompt missing %q\n---\n%s", want, fp.user)
		}
	}
	if !strings.Contains(fp.system, "quality_score") {
		t.Errorf("system prompt missing scoring rubric\n---\n%s", fp.system)
	}
}

func TestExplainChat(t *testing.T) {
	e := &Enricher{cfg: &config.Config{}, provider: &fakeProvider{out: "It is O(n) because of the loop."}}
	answer, err := e.ExplainChat(context.Background(), &ExplainChatRequest{
		Code:     "func Sum(a, b int) int { return a + b }",
		Language: "go",
		Question: "What is the complexity?",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(answer, "O(n)") {
		t.Errorf("unexpected answer: %q", answer)
	}
}

func TestExplainChatValidatesInput(t *testing.T) {
	e := &Enricher{cfg: &config.Config{}, provider: &fakeProvider{out: "answer"}}
	if _, err := e.ExplainChat(context.Background(), &ExplainChatRequest{Code: "x"}); err == nil {
		t.Error("expected error for empty question")
	}
	if _, err := e.ExplainChat(context.Background(), &ExplainChatRequest{Question: "why?"}); err == nil {
		t.Error("expected error for empty code")
	}
}

func TestExplainSolutionStream(t *testing.T) {
	validJSON := `{
		"summary": "Adds two integers and returns the sum.",
		"approach": "Return a + b directly.",
		"time_complexity": "O(1)",
		"space_complexity": "O(1)"
	}`
	fp := &fakeProvider{out: validJSON}
	e := &Enricher{cfg: &config.Config{}, provider: fp}

	var deltas []string
	exp, err := e.ExplainSolutionStream(context.Background(), &ExplainSolutionRequest{
		Code:     "func Sum(a, b int) int { return a + b }",
		Language: "go",
	}, func(delta string) error {
		deltas = append(deltas, delta)
		return nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(deltas) != 1 || deltas[0] != validJSON {
		t.Errorf("expected one delta with the full JSON, got %v", deltas)
	}
	if exp.Summary == "" || exp.TimeComplexity != "O(1)" {
		t.Errorf("expected parsed fields, got %+v", exp)
	}
	if !strings.Contains(fp.system, "quality_score") {
		t.Errorf("expected professional system prompt to mention the scorecard, got\n%s", fp.system)
	}
}

func TestExplainSolutionStreamError(t *testing.T) {
	e := &Enricher{cfg: &config.Config{}, provider: &fakeProvider{err: errors.New("upstream down")}}
	_, err := e.ExplainSolutionStream(context.Background(), &ExplainSolutionRequest{Code: "x"}, nil)
	if err == nil {
		t.Fatal("expected error from provider")
	}
	if !errors.Is(err, ErrAIUpstream) {
		t.Errorf("expected ErrAIUpstream sentinel, got %v", err)
	}
}

func TestExplainChatStream(t *testing.T) {
	fp := &fakeProvider{out: "It is **O(n)** because of the loop:\n\n1. Step one\n2. Step two"}
	e := &Enricher{cfg: &config.Config{}, provider: fp}

	var deltas []string
	answer, err := e.ExplainChatStream(context.Background(), &ExplainChatRequest{
		Code:     "func Sum(a, b int) int { return a + b }",
		Language: "go",
		Question: "What is the complexity?",
	}, func(delta string) error {
		deltas = append(deltas, delta)
		return nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(answer, "O(n)") {
		t.Errorf("unexpected answer: %q", answer)
	}
	if len(deltas) != 1 || deltas[0] != fp.out {
		t.Errorf("expected one delta with the answer, got %v", deltas)
	}
}

func TestExplainChatStreamAbortsOnSinkError(t *testing.T) {
	e := &Enricher{cfg: &config.Config{}, provider: &fakeProvider{out: "answer"}}
	_, err := e.ExplainChatStream(context.Background(), &ExplainChatRequest{
		Code:     "x",
		Language: "go",
		Question: "why?",
	}, func(string) error {
		return errors.New("sink aborted")
	})
	if err == nil {
		t.Fatal("expected the sink error to propagate")
	}
	if !strings.Contains(err.Error(), "sink aborted") {
		t.Errorf("expected sink error to propagate, got %v", err)
	}
}

func TestNvidiaProviderStreaming(t *testing.T) {
	var got nvidiaRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("unexpected authorization header: %q", r.Header.Get("Authorization"))
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		frames := []string{
			`data: {"choices":[{"delta":{"content":"Hello "},"finish_reason":null}]}`,
			`data: {"choices":[{"delta":{"content":"world"},"finish_reason":null}]}`,
			`data: {"choices":[{"delta":{"content":""},"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		}
		for _, f := range frames {
			fmt.Fprintf(w, "%s\n\n", f)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
		}
	}))
	defer srv.Close()

	p := newNvidiaProvider("test-key", "z-ai/glm-5.2", srv.URL, 16384, 0.2, true, 5*time.Second, 10*time.Second)
	var deltas []string
	err := p.GenerateContentStream(context.Background(), "sys", "user", func(delta string) error {
		deltas = append(deltas, delta)
		return nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !got.Stream {
		t.Error("expected stream=true in request body")
	}
	if got.ResponseFormat == nil || got.ResponseFormat.Type != "json_object" {
		t.Errorf("expected response_format json_object in stream, got %+v", got.ResponseFormat)
	}
	want := []string{"Hello ", "world"}
	if !reflect.DeepEqual(deltas, want) {
		t.Errorf("unexpected deltas %v, want %v", deltas, want)
	}
}

func TestNvidiaProviderStreamingSinkErrorAborts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"first"},"finish_reason":null}]}`+"\n\n")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"second"},"finish_reason":null}]}`+"\n\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
	}))
	defer srv.Close()

	p := newNvidiaProvider("test-key", "m", srv.URL, 8192, 0.7, false, 5*time.Second, 10*time.Second)
	err := p.GenerateContentStream(context.Background(), "sys", "user", func(string) error {
		return errors.New("client gone")
	})
	if err == nil {
		t.Fatal("expected sink error to abort the stream")
	}
	if !strings.Contains(err.Error(), "client gone") {
		t.Errorf("expected sink error propagated, got %v", err)
	}
}

func TestNvidiaProviderRetriesTimeoutOnNonStream(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			time.Sleep(250 * time.Millisecond)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"index":0,"message":{"content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()

	p := newNvidiaProvider("test-key", "m", srv.URL, 1024, 0.2, false, 80*time.Millisecond, 10*time.Second)
	p.retryBaseDelay = 10 * time.Millisecond

	out, err := p.GenerateContent(context.Background(), "sys", "user")
	if err != nil {
		t.Fatalf("expected retry to succeed, got %v", err)
	}
	if out != "ok" {
		t.Errorf("out = %q, want ok", out)
	}
	if got := attempts.Load(); got != 2 {
		t.Errorf("attempts = %d, want 2", got)
	}
}

func TestNvidiaProviderStreamTimeoutUsesSharedBudget(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		time.Sleep(250 * time.Millisecond)
	}))
	defer srv.Close()

	p := newNvidiaProvider("test-key", "m", srv.URL, 1024, 0.2, false, 5*time.Second, 60*time.Millisecond)
	p.retryBaseDelay = 5 * time.Millisecond

	started := time.Now()
	err := p.GenerateContentStream(context.Background(), "sys", "user", func(string) error { return nil })
	if err == nil {
		t.Fatal("expected stream timeout error")
	}
	if !errors.Is(err, ErrAITimeout) {
		t.Errorf("err = %v, want ErrAITimeout", err)
	}
	if got := attempts.Load(); got != 1 {
		t.Errorf("attempts = %d, want 1 (a timeout consumes the stream budget)", got)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Errorf("stream timeout took %v, want it bounded by the stream budget", elapsed)
	}
}

func TestNvidiaProviderStreamDeadlineDuringTokens(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"partial"},"finish_reason":null}]}`+"\n\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		time.Sleep(250 * time.Millisecond)
	}))
	defer srv.Close()

	p := newNvidiaProvider("test-key", "m", srv.URL, 1024, 0.2, false, 5*time.Second, 80*time.Millisecond)
	p.retryBaseDelay = 5 * time.Millisecond

	var deltas []string
	err := p.GenerateContentStream(context.Background(), "sys", "user", func(delta string) error {
		deltas = append(deltas, delta)
		return nil
	})
	if err == nil {
		t.Fatal("expected stream deadline error")
	}
	if !errors.Is(err, ErrAITimeout) {
		t.Errorf("err = %v, want ErrAITimeout", err)
	}
	if !reflect.DeepEqual(deltas, []string{"partial"}) {
		t.Errorf("deltas = %v, want [partial]", deltas)
	}
	if got := attempts.Load(); got != 1 {
		t.Errorf("attempts = %d, want 1", got)
	}
}

func TestNvidiaProviderStreamRetriesPreContentHTTPError(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"hello"},"finish_reason":null}]}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
	}))
	defer srv.Close()

	p := newNvidiaProvider("test-key", "m", srv.URL, 1024, 0.2, false, 5*time.Second, 10*time.Second)
	p.retryBaseDelay = 10 * time.Millisecond

	var deltas []string
	err := p.GenerateContentStream(context.Background(), "sys", "user", func(delta string) error {
		deltas = append(deltas, delta)
		return nil
	})
	if err != nil {
		t.Fatalf("expected retry to succeed, got %v", err)
	}
	if got := attempts.Load(); got != 2 {
		t.Errorf("attempts = %d, want 2", got)
	}
	if !reflect.DeepEqual(deltas, []string{"hello"}) {
		t.Errorf("deltas = %v, want [hello]", deltas)
	}
}

func TestNvidiaProviderTimeoutWrapsSentinel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
	}))
	defer srv.Close()

	p := newNvidiaProvider("test-key", "m", srv.URL, 1024, 0.2, false, 40*time.Millisecond, 10*time.Second)
	p.retryBaseDelay = 5 * time.Millisecond

	_, err := p.GenerateContent(context.Background(), "sys", "user")
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !errors.Is(err, ErrAITimeout) {
		t.Errorf("err = %v, want ErrAITimeout", err)
	}
}

func TestNvidiaProviderDoesNotRetryClientCancel(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		time.Sleep(300 * time.Millisecond)
	}))
	defer srv.Close()

	p := newNvidiaProvider("test-key", "m", srv.URL, 1024, 0.2, false, 5*time.Second, 10*time.Second)
	p.retryBaseDelay = 5 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	_, err := p.GenerateContent(ctx, "sys", "user")
	if err == nil {
		t.Fatal("expected client cancellation error")
	}
	if errors.Is(err, ErrAITimeout) {
		t.Errorf("client cancellation must not be classified as an upstream timeout: %v", err)
	}
	if got := attempts.Load(); got != 1 {
		t.Errorf("attempts = %d, want 1 (no retry after client cancel)", got)
	}
}

func TestValidateExplainResponse(t *testing.T) {
	valid := &store.SolutionExplanation{
		Summary:         "s",
		Approach:        "a",
		TimeComplexity:  "O(n)",
		SpaceComplexity: "O(1)",
	}
	if err := validateExplainResponse(valid); err != nil {
		t.Errorf("expected no error, got %v", err)
	}

	cases := []*store.SolutionExplanation{
		nil,
		{},
		{Summary: "s"},
		{Summary: "s", Approach: "a"},
		{Summary: "s", Approach: "a", TimeComplexity: "O(n)"},
	}
	for i, c := range cases {
		if err := validateExplainResponse(c); err == nil {
			t.Errorf("case %d: expected error", i)
		}
	}
}

func TestNvidiaProviderRequestBody(t *testing.T) {
	var got nvidiaRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("unexpected authorization header: %q", r.Header.Get("Authorization"))
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"choices":[{"index":0,"message":{"content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	p := newNvidiaProvider("test-key", "z-ai/glm-5.2", srv.URL, 16384, 0.2, true, 5*time.Second, 10*time.Second)
	out, err := p.GenerateContent(context.Background(), "sys", "user")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out != "ok" {
		t.Errorf("unexpected output %q", out)
	}
	if got.Model != "z-ai/glm-5.2" {
		t.Errorf("unexpected model %q", got.Model)
	}
	if got.MaxTokens != 16384 {
		t.Errorf("expected max_tokens 16384, got %d", got.MaxTokens)
	}
	if got.Temperature != 0.2 {
		t.Errorf("expected temperature 0.2, got %v", got.Temperature)
	}
	if got.ResponseFormat == nil || got.ResponseFormat.Type != "json_object" {
		t.Errorf("expected response_format json_object, got %+v", got.ResponseFormat)
	}

	got = nvidiaRequest{}
	p2 := newNvidiaProvider("test-key", "m", srv.URL, 8192, 0.7, false, 5*time.Second, 10*time.Second)
	if _, err := p2.GenerateContent(context.Background(), "sys", "user"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.ResponseFormat != nil {
		t.Errorf("expected no response_format when jsonMode off, got %+v", got.ResponseFormat)
	}
	if got.MaxTokens != 8192 || got.Temperature != 0.7 {
		t.Errorf("expected default knobs, got max_tokens=%d temperature=%v", got.MaxTokens, got.Temperature)
	}
}

func TestNvidiaProviderTruncationIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"choices":[{"index":0,"message":{"content":"partial"},"finish_reason":"length"}]}`))
	}))
	defer srv.Close()

	p := newNvidiaProvider("test-key", "m", srv.URL, 8192, 0.7, false, 5*time.Second, 10*time.Second)
	_, err := p.GenerateContent(context.Background(), "sys", "user")
	if err == nil {
		t.Fatal("expected truncation to be an error")
	}
	if !errors.Is(err, ErrAIInvalidResponse) {
		t.Errorf("expected ErrAIInvalidResponse, got %v", err)
	}
}
