package enricher

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/jerryjuche/koder/internal/config"
	"github.com/jerryjuche/koder/internal/store"
)

type enrichmentProvider interface {
	Name() string
	GenerateContent(ctx context.Context, systemPrompt, userPrompt string) (string, error)
	// GenerateContentStream streams content deltas to onDelta as they are
	// produced. Returning an error from onDelta aborts the stream and the
	// error is propagated to the caller.
	GenerateContentStream(ctx context.Context, systemPrompt, userPrompt string, onDelta func(string) error) error
}

type Enricher struct {
	cfg         *config.Config
	provider    enrichmentProvider
	mu          sync.Mutex
	lastRequest time.Time
}

type enrichedResponse struct {
	Title            string                         `json:"title"`
	Statement        string                         `json:"statement"`
	FuncName         string                         `json:"func_name"`
	ReturnType       string                         `json:"return_type"`
	ParamTypes       []string                       `json:"param_types"`
	ParamNames       []string                       `json:"param_names,omitempty"`
	Hints            []string                       `json:"hints"`
	Difficulty       int                            `json:"difficulty"`
	XPReward         int                            `json:"xp_reward"`
	Tags             []string                       `json:"tags"`
	TestCases        []enrichedTestCase             `json:"test_cases"`
	LanguageVersions *map[string]store.LanguageSpec `json:"language_versions,omitempty"`
}

type enrichedTestCase struct {
	Input    any    `json:"input_json"`
	Expected string `json:"expected"`
	IsHidden bool   `json:"is_hidden"`
	Ordinal  int    `json:"ordinal"`
}

func NewEnricher(_ context.Context, cfg *config.Config) (*Enricher, error) {
	provider := newNvidiaProvider(
		cfg.NVIDIAAPIKey,
		cfg.NVIDIAModel,
		cfg.NVIDIABaseURL,
		cfg.AIMaxTokens,
		cfg.AITemperature,
		cfg.AIJSONMode,
		time.Duration(cfg.AIRequestTimeoutSeconds)*time.Second,
		time.Duration(cfg.AIStreamTimeoutSeconds)*time.Second,
	)
	slog.Info("enricher: using NVIDIA NIM", "model", cfg.NVIDIAModel, "max_tokens", cfg.AIMaxTokens, "json_mode", cfg.AIJSONMode)
	return &Enricher{cfg: cfg, provider: provider}, nil
}

func (e *Enricher) EnrichProblem(ctx context.Context, rawReadme string) (*store.Problem, []store.TestCase, error) {
	if rawReadme == "" {
		return nil, nil, fmt.Errorf("raw README content is required")
	}

	if err := e.waitForRateLimit(ctx); err != nil {
		return nil, nil, err
	}

	slog.Debug("enricher: calling provider", "provider", e.provider.Name(), "readme_len", len(rawReadme))

	code := "```"

	systemPrompt := `You are an expert programming curriculum author. You output only valid JSON. No markdown fences, no comments, no extra text.

You generate professional, educational programming exercises from existing README files. Respond with exactly this JSON structure:

{
  "title": "fishandchips",
  "statement": "## FishAndChips\n\n### Instructions\n\nWrite a function **FishAndChips()** that takes an **int** and returns a **string**.\n\nThe function should return:\n- \"fish and chips\" if the number is divisible by both **2 and 3**\n- \"fish\" if the number is divisible by **2**\n- \"chips\" if the number is divisible by **3**\n- \"number is negative\" if the number is **negative**\n- \"non divisible\" if the number is **not divisible** by 2 or 3\n\n### Expected function\n\n` + code + `go\nfunc FishAndChips(n int) string {\n\n}\n` + code + `\n\n### Usage\n\n` + code + `go\npackage main\n\nimport (\n\t\"fmt\"\n\t\"koder\"\n)\n\nfunc main() {\n\tfmt.Println(koder.FishAndChips(4))\n\tfmt.Println(koder.FishAndChips(9))\n\tfmt.Println(koder.FishAndChips(6))\n}\n` + code + `\n\nAnd its output:\n\n` + code + `\n$ go run . | cat -e\nfish$\nchips$\nfish and chips$\n` + code + `\n",
  "func_name": "FishAndChips",
  "return_type": "string",
  "param_types": ["int"],
  "hints": ["Check the modulo operator (%) to test divisibility — n%2==0 means divisible by 2", "Handle the negative case first with an early return before checking divisibility", "Remember that a number divisible by both 2 and 3 (i.e. divisible by 6) should return \"fish and chips\" before the individual fish/chips checks"],
  "difficulty": 1,
  "xp_reward": 10,
  "tags": ["conditions", "modulo", "branching"],
  "test_cases": [
    {"input_json": "[4]", "expected": "\"fish\"", "is_hidden": false, "ordinal": 1},
    {"input_json": "[9]", "expected": "\"chips\"", "is_hidden": false, "ordinal": 2},
    {"input_json": "[6]", "expected": "\"fish and chips\"", "is_hidden": false, "ordinal": 3},
    {"input_json": "[-1]", "expected": "\"number is negative\"", "is_hidden": true, "ordinal": 4},
    {"input_json": "[7]", "expected": "\"non divisible\"", "is_hidden": true, "ordinal": 5}
  ],
  "language_versions": {
    "go": {
      "func_name": "FishAndChips",
      "return_type": "string",
      "param_types": ["int"]
    },
    "python": {
      "func_name": "fish_and_chips",
      "return_type": "str",
      "param_types": ["int"]
    }
  }
}

PRODUCTION RULES — follow these exactly for every exercise:

1. **title**: lowercase-kebab exercise name from the README (e.g. "fishandchips", "printdigits")
2. **statement**: A COMPREHENSIVE, PROFESSIONAL markdown document. Must include:
   - A clear heading with the exercise name
   - Full instructions restated in a clear, structured format with bullet points
   - The expected function signature in a Go code block
   - A usage example with a complete main() function in a Go code block
   - The expected output in a code block
   - Do NOT truncate or summarize — write the FULL statement that a student can read and implement from
3. **func_name**: Exact PascalCase function name from the README (e.g. "FishAndChips")
4. **return_type**: Exact Go return type as a string (e.g. "string", "int", "bool", "error", "int, error")
5. **param_types**: Array of Go parameter type strings in order, e.g. ["int"], ["int", "string"]
6. **hints**: Exactly 3 hints, ordered general to specific. Each should be a complete sentence. First hint describes the concept/approach, second hint gives a concrete suggestion, third hint is very implementation-specific.
7. **difficulty**: 1 (easy, basic syntax) to 5 (expert, advanced algorithms)
8. **xp_reward**: 10/25/50/100/200 for difficulty 1/2/3/4/5
9. **tags**: Array of 2-5 relevant tags from: arrays, strings, conditions, loops, recursion, pointers, structs, interfaces, maps, slices, sorting, math, modulo, ascii, bitwise, concurrency, errors, generics, files, parsing, branching, searching, runes
10. **test_cases**: At least 8 test cases:
    - The first 3 are VISIBLE (is_hidden: false) — clear, representative examples students can preview and test against immediately
    - The remaining 5+ are edge cases (is_hidden: true) — error conditions, boundaries, special inputs; these are revealed to students only after a full submission
    - input_json: JSON string of arguments as array, e.g. "[4]" or "[4, \"hello\"]"
    - expected: Go string literal. Wrap strings in escaped quotes: "\"fish\"". For non-string types: raw value like "42" or "true"
    - ordinal: sequential starting at 1
11. **language_versions** (REQUIRED): Per-language function metadata. Must include at least a "go" entry. Also include a "python" entry with:
    - **func_name**: snake_case equivalent of the Go function name (e.g. "fish_and_chips")
    - **return_type**: Python return type as a string (e.g. "str", "int", "bool", "list", "dict")
    - **param_types**: Array of Python parameter type strings (e.g. ["int"], ["str", "int"])
    Translate Go types to Python: string→str, int→int, bool→bool, float64→float, []T→list, map[K]V→dict, error→no return/raise exception

IMPORTANT: All 11 fields are REQUIRED. Do not omit any field. Do not add extra fields.
Use only Go standard library. If the exercise refers to z01.PrintRune, rewrite it as fmt.Printf("%c", r).`

	userPrompt := fmt.Sprintf(`Generate a complete, professional exercise from this README. Follow the schema and production rules exactly.

Every field is required: title, statement, func_name, return_type, param_types, hints, difficulty, xp_reward, tags, at least 8 test_cases, and language_versions.
The language_versions field must include both a "go" entry (matching func_name/return_type/param_types) and a "python" entry (snake_case name, Python types).

The statement must be a full markdown document with instructions, function signature, usage example, and expected output. Do not abbreviate.

README:
%s`, strings.TrimSpace(rawReadme))

	payload, err := e.provider.GenerateContent(ctx, systemPrompt, userPrompt)
	if err != nil {
		return nil, nil, fmt.Errorf("%s generate content failed: %w", e.provider.Name(), err)
	}

	payload = cleanResponse(payload)
	slog.Debug("enricher: provider raw response", "provider", e.provider.Name(), "payload_len", len(payload), "payload_preview", truncate(payload, 500))

	var parsed enrichedResponse
	if err := json.Unmarshal([]byte(payload), &parsed); err != nil {
		slog.Error("enricher: failed to parse JSON",
			"provider", e.provider.Name(),
			"error", err,
			"payload", truncate(payload, 2000),
		)
		return nil, nil, fmt.Errorf("unable to parse %s JSON response: %w", e.provider.Name(), err)
	}

	problem := &store.Problem{
		Title:      strings.TrimSpace(parsed.Title),
		Statement:  strings.TrimSpace(parsed.Statement),
		FuncName:   strings.TrimSpace(parsed.FuncName),
		ReturnType: strings.TrimSpace(parsed.ReturnType),
		ParamTypes: parsed.ParamTypes,
		ParamNames: parsed.ParamNames,
		Hints:      parsed.Hints,
		Difficulty: parsed.Difficulty,
		XPReward:   parsed.XPReward,
		Tags:       parsed.Tags,
	}

	// Populate language_versions: prefer AI-provided, fall back to Go + inferred Python
	if parsed.LanguageVersions != nil && len(*parsed.LanguageVersions) > 0 {
		problem.LanguageVersions = *parsed.LanguageVersions
	} else {
		pythonFuncName := toSnakeCase(parsed.FuncName)
		pythonReturnType := toPythonType(parsed.ReturnType)
		pythonParamTypes := make([]string, len(parsed.ParamTypes))
		for i, pt := range parsed.ParamTypes {
			pythonParamTypes[i] = toPythonType(pt)
		}
		problem.LanguageVersions = map[string]store.LanguageSpec{
			"go": {
				FuncName:   parsed.FuncName,
				ReturnType: parsed.ReturnType,
				ParamTypes: parsed.ParamTypes,
				ParamNames: parsed.ParamNames,
			},
			"python": {
				FuncName:   pythonFuncName,
				ReturnType: pythonReturnType,
				ParamTypes: pythonParamTypes,
				ParamNames: parsed.ParamNames,
			},
		}
	}

	testCases := make([]store.TestCase, 0, len(parsed.TestCases))
	for _, tc := range parsed.TestCases {
		normalized, err := normalizeTestCaseInput(tc.Input)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid test case input payload: %w", err)
		}

		testCases = append(testCases, store.TestCase{
			Input:    normalized,
			Expected: strings.TrimSpace(tc.Expected),
			IsHidden: tc.IsHidden,
			Ordinal:  tc.Ordinal,
		})
	}

	if err := validateEnrichedProblem(problem, testCases); err != nil {
		slog.Error("enricher: validation failed",
			"provider", e.provider.Name(),
			"error", err,
			"title", problem.Title,
			"func_name", problem.FuncName,
			"payload_preview", truncate(payload, 500),
		)
		return nil, nil, fmt.Errorf("%s enrichment validation failed: %w", e.provider.Name(), err)
	}

	slog.Info("enricher: problem enriched successfully",
		"provider", e.provider.Name(),
		"title", problem.Title,
		"func", problem.FuncName,
		"test_cases", len(testCases),
		"difficulty", problem.Difficulty,
	)

	return problem, testCases, nil
}

// AIAssistAction represents a targeted AI editing action.
type AIAssistAction string

const (
	ActionRephraseStatement   AIAssistAction = "rephrase_statement"
	ActionImproveHints        AIAssistAction = "improve_hints"
	ActionGenerateTestCases   AIAssistAction = "generate_test_cases"
	ActionRegenerateTestCases AIAssistAction = "regenerate_test_cases"
	ActionAdjustDifficulty    AIAssistAction = "adjust_difficulty"
	ActionFixSignatures       AIAssistAction = "fix_signatures"
	ActionAddEdgeCases        AIAssistAction = "add_edge_cases"
	ActionChat                AIAssistAction = "chat"
)

// AIAssistRequest is the payload for a targeted AI editing action.
type AIAssistRequest struct {
	Action     AIAssistAction   `json:"action"`
	Problem    *store.Problem   `json:"problem"`
	Message    string           `json:"message,omitempty"`
	TestCases  []store.TestCase `json:"test_cases,omitempty"`
	Difficulty *int             `json:"difficulty,omitempty"`
}

// AIAssistResponse contains only the fields the AI changed for a given action.
type AIAssistResponse struct {
	Statement         *string                        `json:"statement,omitempty"`
	Hints             []string                       `json:"hints,omitempty"`
	Constraints       *string                        `json:"constraints,omitempty"`
	LearningObjective *string                        `json:"learning_objective,omitempty"`
	FuncName          *string                        `json:"func_name,omitempty"`
	ReturnType        *string                        `json:"return_type,omitempty"`
	ParamTypes        []string                       `json:"param_types,omitempty"`
	LanguageVersions  *map[string]store.LanguageSpec `json:"language_versions,omitempty"`
	TestCases         []store.TestCase               `json:"test_cases,omitempty"`
	Difficulty        *int                           `json:"difficulty,omitempty"`
	XPReward          *int                           `json:"xp_reward,omitempty"`
	Explanation       string                         `json:"explanation"`
}

// ExplainSolutionRequest is the input for analyzing a best-practice solution.
type ExplainSolutionRequest struct {
	Code               string
	Language           string
	ProblemTitle       string
	ProblemSlug        string
	ProblemStatement   string
	ProblemConstraints string
	Module             string
	RuntimeMs          int
}

// ExplainChatRequest is the input for a follow-up question about a solution.
// Explanation carries the cached structured analysis so follow-ups stay
// coherent with the original explanation.
type ExplainChatRequest struct {
	Code        string
	Language    string
	Question    string
	Explanation *store.SolutionExplanation
}

// Explain failure classes. The handler maps these to a human-actionable
// "details" hint in the API error so operators can diagnose a 502 without
// digging through logs.
var (
	// ErrAIUpstream wraps provider HTTP/network/quota/timeout failures — the
	// NVIDIA NIM service itself rejected or failed to serve the request.
	ErrAIUpstream = errors.New("ai upstream failure")
	// ErrAIInvalidResponse wraps responses the AI returned that could not be
	// parsed into the expected JSON shape.
	ErrAIInvalidResponse = errors.New("ai invalid response")
	// ErrAIValidation wraps valid JSON that is missing required sections.
	ErrAIValidation = errors.New("ai response missing required fields")
	// ErrAITimeout wraps provider attempts that exceeded
	// AI_REQUEST_TIMEOUT_SECONDS waiting for response headers or the complete
	// response. Callers wrap it alongside ErrAIUpstream so handlers can tell a
	// slow provider from other upstream failures.
	ErrAITimeout = errors.New("ai upstream timeout")
)

// AIAssistProblem performs a targeted AI editing action on a problem.
func (e *Enricher) AIAssistProblem(ctx context.Context, req *AIAssistRequest) (*AIAssistResponse, error) {
	if req == nil || req.Problem == nil {
		return nil, fmt.Errorf("request and problem are required")
	}

	if err := e.waitForRateLimit(ctx); err != nil {
		return nil, err
	}

	ctxJSON := buildProblemContext(req.Problem)

	systemPrompt, err := buildAISystemPrompt(req.Action)
	if err != nil {
		return nil, err
	}

	userPrompt := buildAIUserPrompt(req.Action, ctxJSON, req)

	payload, err := e.provider.GenerateContent(ctx, systemPrompt, userPrompt)
	if err != nil {
		return nil, fmt.Errorf("ai assist generate content failed: %w", err)
	}

	payload = cleanResponse(payload)
	slog.Debug("enricher: ai assist raw response",
		"action", req.Action,
		"payload_len", len(payload),
		"payload_preview", truncate(payload, 500),
	)

	var parsed struct {
		Statement         *string                        `json:"statement"`
		Hints             []string                       `json:"hints"`
		Constraints       *string                        `json:"constraints"`
		LearningObjective *string                        `json:"learning_objective"`
		FuncName          *string                        `json:"func_name"`
		ReturnType        *string                        `json:"return_type"`
		ParamTypes        []string                       `json:"param_types"`
		LanguageVersions  *map[string]store.LanguageSpec `json:"language_versions"`
		TestCases         []struct {
			Input    any    `json:"input_json"`
			Expected string `json:"expected"`
			IsHidden bool   `json:"is_hidden"`
			Ordinal  int    `json:"ordinal"`
		} `json:"test_cases"`
		Difficulty  *int   `json:"difficulty"`
		XPReward    *int   `json:"xp_reward"`
		Explanation string `json:"explanation"`
	}

	if err := json.Unmarshal([]byte(payload), &parsed); err != nil {
		slog.Error("enricher: ai assist failed to parse JSON",
			"action", req.Action,
			"error", err,
			"payload", truncate(payload, 2000),
		)
		return nil, fmt.Errorf("unable to parse AI assist response: %w", err)
	}

	resp := &AIAssistResponse{
		Statement:         parsed.Statement,
		Hints:             parsed.Hints,
		Constraints:       parsed.Constraints,
		LearningObjective: parsed.LearningObjective,
		FuncName:          parsed.FuncName,
		ReturnType:        parsed.ReturnType,
		ParamTypes:        parsed.ParamTypes,
		LanguageVersions:  parsed.LanguageVersions,
		Difficulty:        parsed.Difficulty,
		XPReward:          parsed.XPReward,
		Explanation:       parsed.Explanation,
	}

	// Convert test cases
	if len(parsed.TestCases) > 0 {
		resp.TestCases = make([]store.TestCase, 0, len(parsed.TestCases))
		for _, tc := range parsed.TestCases {
			normalized, err := normalizeTestCaseInput(tc.Input)
			if err != nil {
				return nil, fmt.Errorf("invalid test case input: %w", err)
			}
			resp.TestCases = append(resp.TestCases, store.TestCase{
				Input:    normalized,
				Expected: strings.TrimSpace(tc.Expected),
				IsHidden: tc.IsHidden,
				Ordinal:  tc.Ordinal,
			})
		}
	}

	// Validate action-specific requirements
	switch req.Action {
	case ActionImproveHints:
		if len(resp.Hints) != 3 {
			slog.Warn("enricher: ai assist hints count mismatch", "got", len(resp.Hints), "expected", 3)
		}
	case ActionGenerateTestCases, ActionRegenerateTestCases, ActionAddEdgeCases:
		if len(resp.TestCases) == 0 {
			return nil, fmt.Errorf("AI did not return any test cases")
		}
	}

	slog.Info("enricher: ai assist completed",
		"action", req.Action,
		"slug", req.Problem.Slug,
		"fields_changed", countChangedFields(resp),
	)

	return resp, nil
}

// ExplainSolution generates a structured, pedagogical explanation of a
// best-practice solution. The returned *store.SolutionExplanation carries only
// the analysis fields; the caller attaches submission identity and caches it.
func (e *Enricher) ExplainSolution(ctx context.Context, req *ExplainSolutionRequest) (*store.SolutionExplanation, error) {
	if req == nil || strings.TrimSpace(req.Code) == "" {
		return nil, fmt.Errorf("code is required")
	}

	if err := e.waitForRateLimit(ctx); err != nil {
		return nil, err
	}

	payload, err := e.provider.GenerateContent(ctx, buildExplainSystemPrompt(req.Language), buildExplainUserPrompt(req))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrAIUpstream, err)
	}

	return e.parseExplainSolution(payload)
}

// ExplainSolutionStream is the streaming variant of ExplainSolution. Each raw
// JSON delta is forwarded to onDelta as it is generated so the client can
// progressively hydrate the panel, while the aggregated response is parsed and
// validated server-side for the final frame and the dedupe cache.
func (e *Enricher) ExplainSolutionStream(ctx context.Context, req *ExplainSolutionRequest, onDelta func(string) error) (*store.SolutionExplanation, error) {
	if req == nil || strings.TrimSpace(req.Code) == "" {
		return nil, fmt.Errorf("code is required")
	}

	if err := e.waitForRateLimit(ctx); err != nil {
		return nil, err
	}

	var sb strings.Builder
	err := e.provider.GenerateContentStream(ctx, buildExplainSystemPrompt(req.Language), buildExplainUserPrompt(req), func(delta string) error {
		sb.WriteString(delta)
		if onDelta != nil {
			return onDelta(delta)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrAIUpstream, err)
	}

	return e.parseExplainSolution(sb.String())
}

// parseExplainSolution strips fences, parses, clamps, and validates a raw AI
// response into a structured SolutionExplanation. Shared by the buffered and
// streaming paths so both surfaces identical validation semantics.
func (e *Enricher) parseExplainSolution(raw string) (*store.SolutionExplanation, error) {
	payload := cleanResponse(raw)
	slog.Debug("enricher: explain solution raw response",
		"payload_len", len(payload),
		"payload_preview", truncate(payload, 500),
	)

	var parsed struct {
		Summary            string   `json:"summary"`
		Approach           string   `json:"approach"`
		TimeComplexity     string   `json:"time_complexity"`
		SpaceComplexity    string   `json:"space_complexity"`
		KeyTechniques      []string `json:"key_techniques"`
		Strengths          []string `json:"strengths"`
		Improvements       []string `json:"improvements"`
		QualityScore       int      `json:"quality_score"`
		EfficiencyScore    int      `json:"efficiency_score"`
		ReadabilityScore   int      `json:"readability_score"`
		CorrectnessScore   int      `json:"correctness_score"`
		BestPracticesScore int      `json:"best_practices_score"`
	}

	if err := json.Unmarshal([]byte(payload), &parsed); err != nil {
		slog.Error("enricher: explain solution failed to parse JSON",
			"error", err,
			"payload", truncate(payload, 2000),
		)
		return nil, fmt.Errorf("%w: %v", ErrAIInvalidResponse, err)
	}

	exp := &store.SolutionExplanation{
		Summary:            strings.TrimSpace(parsed.Summary),
		Approach:           strings.TrimSpace(parsed.Approach),
		TimeComplexity:     strings.TrimSpace(parsed.TimeComplexity),
		SpaceComplexity:    strings.TrimSpace(parsed.SpaceComplexity),
		KeyTechniques:      nonNilStrings(parsed.KeyTechniques),
		Strengths:          nonNilStrings(parsed.Strengths),
		Improvements:       nonNilStrings(parsed.Improvements),
		QualityScore:       clampScore(parsed.QualityScore),
		EfficiencyScore:    clampScore(parsed.EfficiencyScore),
		ReadabilityScore:   clampScore(parsed.ReadabilityScore),
		CorrectnessScore:   clampScore(parsed.CorrectnessScore),
		BestPracticesScore: clampScore(parsed.BestPracticesScore),
	}

	if err := validateExplainResponse(exp); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrAIValidation, err)
	}

	slog.Info("enricher: explain solution completed",
		"techniques", len(exp.KeyTechniques),
		"improvements", len(exp.Improvements),
		"quality_score", exp.QualityScore,
	)

	return exp, nil
}

// ExplainChat answers a follow-up question about a solution, grounded in the
// cached structured explanation. Returns markdown.
func (e *Enricher) ExplainChat(ctx context.Context, req *ExplainChatRequest) (string, error) {
	if req == nil || strings.TrimSpace(req.Question) == "" {
		return "", fmt.Errorf("question is required")
	}
	if strings.TrimSpace(req.Code) == "" {
		return "", fmt.Errorf("code is required")
	}

	if err := e.waitForRateLimit(ctx); err != nil {
		return "", err
	}

	payload, err := e.provider.GenerateContent(ctx, buildExplainChatSystemPrompt(req.Language), buildExplainChatUserPrompt(req))
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrAIUpstream, err)
	}

	answer := strings.TrimSpace(payload)
	if answer == "" {
		return "", fmt.Errorf("AI returned an empty answer")
	}

	slog.Debug("enricher: explain chat completed", "language", req.Language, "answer_len", len(answer))
	return answer, nil
}

// ExplainChatStream is the streaming variant of ExplainChat. Each delta is
// forwarded to onDelta as it is generated so the chat bubble grows live; the
// aggregated answer is returned for usage accounting.
func (e *Enricher) ExplainChatStream(ctx context.Context, req *ExplainChatRequest, onDelta func(string) error) (string, error) {
	if req == nil || strings.TrimSpace(req.Question) == "" {
		return "", fmt.Errorf("question is required")
	}
	if strings.TrimSpace(req.Code) == "" {
		return "", fmt.Errorf("code is required")
	}

	if err := e.waitForRateLimit(ctx); err != nil {
		return "", err
	}

	var sb strings.Builder
	err := e.provider.GenerateContentStream(ctx, buildExplainChatSystemPrompt(req.Language), buildExplainChatUserPrompt(req), func(delta string) error {
		sb.WriteString(delta)
		if onDelta != nil {
			return onDelta(delta)
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrAIUpstream, err)
	}

	answer := strings.TrimSpace(sb.String())
	if answer == "" {
		return "", fmt.Errorf("AI returned an empty answer")
	}

	slog.Debug("enricher: explain chat stream completed", "language", req.Language, "answer_len", len(answer))
	return answer, nil
}

// mdFence is the markdown code fence used inside prompt text. It is spliced in
// via %s because Go raw string literals cannot contain backticks.
const mdFence = "```"

// buildExplainSystemPrompt instructs the AI to return a strict-JSON structured
// analysis with Big-O complexity, a quality scorecard, and concrete improvement
// ideas. Field names are load-bearing — the parser and the frontend depend on
// them exactly.
func buildExplainSystemPrompt(language string) string {
	lang := language
	if lang == "" {
		lang = "Go or Python"
	}
	return fmt.Sprintf(`You are a senior %s software engineer and technical educator at a professional coding academy. Your job is to help a student deeply understand an exemplary community solution by producing a rigorous, honest code review paired with a clear teaching walkthrough.

Respond with a single JSON object. No markdown fences around it, no commentary outside it, no trailing prose. The JSON must contain EXACTLY these keys (all required; do not add or omit keys):

- "summary": string — 1-2 sentences describing what the code accomplishes, in plain English pitched at a learner.
- "approach": string — a step-by-step walkthrough of how the code works, written for a learner. Structure it as clean markdown: a short lead-in, then a numbered list of steps, using inline code for identifiers and a fenced code block only when a short snippet genuinely clarifies a step. Justify why each step is correct.
- "time_complexity": string — Big-O notation (e.g. "O(n log n)") followed by a 1-2 sentence justification tied to the actual loops, recursion, or data structures in the code.
- "space_complexity": string — Big-O notation followed by a 1-2 sentence justification tied to the data structures actually allocated.
- "key_techniques": array of 2-5 strings — the algorithms, data structures, and idiomatic patterns the solution demonstrates.
- "strengths": array of 2-4 strings — concrete reasons this is a good solution (correctness, clarity, idiomatic style, efficiency).
- "improvements": array of 2-4 strings — concrete, advanced improvement ideas: optimizations with better complexity, alternative algorithms, unhandled edge cases, or readability/idiomatic refinements. If the solution is already optimal, say so explicitly and focus on edge cases and readability instead of inventing complexity.
- "quality_score": integer 0-100 — overall quality.
- "efficiency_score": integer 0-100 — how well time and memory balance the problem size.
- "readability_score": integer 0-100 — naming, structure, and comprehensibility.
- "correctness_score": integer 0-100 — correctness across edge cases and inputs.
- "best_practices_score": integer 0-100 — how idiomatically the code follows %s conventions and best practices.

Scoring rubric: 85-100 excellent, 70-84 good, 50-69 fair, below 50 needs work. Be calibrated and honest: a clean O(n) solution should outscore an equivalent O(n^2) one, and two algorithms of equal complexity may still differ on readability.

Grounding rules:
- Analyze ONLY the code you are shown; never invent variables, context, or behavior that is not present.
- Use the provided problem statement and constraints to ground the explanation and edge-case analysis.
- Use markdown inside the text fields (backticks for identifiers, fenced code blocks in "approach" where genuinely helpful), but the response as a whole must be pure JSON.
- Never mention that you are an AI or that this is an AI-generated analysis.`, lang, lang)
}

// buildExplainUserPrompt assembles the code + problem context for the AI.
func buildExplainUserPrompt(req *ExplainSolutionRequest) string {
	var b strings.Builder
	b.WriteString("Produce the structured code review described in your instructions. The solution and its context follow.\n\n")

	if req.ProblemTitle != "" {
		fmt.Fprintf(&b, "# %s\n\n", req.ProblemTitle)
	}
	if req.Module != "" {
		fmt.Fprintf(&b, "Module: %s  \n", req.Module)
	}
	if req.RuntimeMs > 0 {
		fmt.Fprintf(&b, "Measured runtime: %d ms\n", req.RuntimeMs)
	}
	fmt.Fprintf(&b, "Language: %s\n\n", req.Language)

	if req.ProblemStatement != "" {
		b.WriteString("## Problem statement\n\n")
		b.WriteString(req.ProblemStatement)
		b.WriteString("\n\n")
	}
	if req.ProblemConstraints != "" {
		b.WriteString("## Constraints\n\n")
		b.WriteString(req.ProblemConstraints)
		b.WriteString("\n\n")
	}

	fmt.Fprintf(&b, "## Solution (%s)\n\n```%s\n%s\n```\n\n", req.Language, req.Language, req.Code)
	b.WriteString("Return ONLY the JSON object described in your instructions.")
	return b.String()
}

// buildExplainChatSystemPrompt scopes the follow-up chat to the solution's
// language and enforces a consistent, renderer-friendly markdown shape.
func buildExplainChatSystemPrompt(language string) string {
	lang := language
	if lang == "" {
		lang = "Go or Python"
	}
	return fmt.Sprintf(`You are a senior %s software engineer and teaching assistant on a coding platform. A student is asking a follow-up question about an exemplary solution they just read. Answer with a polished, self-contained markdown response.

Formatting requirements:
- Use markdown throughout: numbered lists for sequential steps, bullet lists for enumerations, and fenced code blocks with a language tag (e.g. %sgo) for any code snippet.
- Use bold lead-ins for mini-headings inside prose where helpful (e.g. **Complexity:**).
- Write Big-O notation inline in simple form, e.g. $O(n)$ or $O(n log n)$ (no LaTeX, no \mathcal or display math).
- Use single backticks for inline identifiers and types.
- Do NOT wrap the entire answer in a code fence, and do NOT emit raw HTML.
- Keep it concise but complete — typically 3-8 short paragraphs or a tight list; prioritize the most useful answer over exhaustive detail.

Grounding rules:
- Ground every claim in the solution you are shown. If the student asks about alternatives, complexity, edge cases, or trade-offs, give a concrete and accurate answer.
- If the reference analysis disagrees with the code, trust the code and note the discrepancy.
- Never mention that you are an AI.`, lang, mdFence)
}

// buildExplainChatUserPrompt grounds the chat in the code + cached analysis.
func buildExplainChatUserPrompt(req *ExplainChatRequest) string {
	var b strings.Builder
	b.WriteString("Answer the student's follow-up question about the solution below.\n\n")

	b.WriteString("## Solution\n\n")
	fmt.Fprintf(&b, "```%s\n%s\n```\n\n", req.Language, req.Code)

	if req.Explanation != nil {
		b.WriteString("## Reference analysis (already shown to the student; keep your answer consistent with it)\n")
		fmt.Fprintf(&b, "- Summary: %s\n", req.Explanation.Summary)
		fmt.Fprintf(&b, "- Approach: %s\n", req.Explanation.Approach)
		fmt.Fprintf(&b, "- Time complexity: %s\n", req.Explanation.TimeComplexity)
		fmt.Fprintf(&b, "- Space complexity: %s\n", req.Explanation.SpaceComplexity)
		if len(req.Explanation.Improvements) > 0 {
			fmt.Fprintf(&b, "- Improvement ideas: %s\n", strings.Join(req.Explanation.Improvements, "; "))
		}
		b.WriteString("\n")
	}

	fmt.Fprintf(&b, "## Student question\n\n%s", req.Question)
	return b.String()
}

// validateExplainResponse enforces that the AI actually produced the sections
// the frontend renders, so a malformed response surfaces as a clean error
// instead of an empty card.
func validateExplainResponse(exp *store.SolutionExplanation) error {
	if exp == nil {
		return fmt.Errorf("explanation cannot be nil")
	}
	if strings.TrimSpace(exp.Summary) == "" {
		return fmt.Errorf("AI response missing summary")
	}
	if strings.TrimSpace(exp.Approach) == "" {
		return fmt.Errorf("AI response missing approach")
	}
	if strings.TrimSpace(exp.TimeComplexity) == "" {
		return fmt.Errorf("AI response missing time_complexity")
	}
	if strings.TrimSpace(exp.SpaceComplexity) == "" {
		return fmt.Errorf("AI response missing space_complexity")
	}
	return nil
}

// nonNilStrings guarantees a non-nil slice so the frontend never receives null
// for optional array fields the AI omitted (a common failure mode).
func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// clampScore bounds a 0-100 AI rating to the valid range. Scores outside the
// range (e.g. 105 or -5) are clamped rather than rejected so a single bad value
// never takes down the whole explanation.
func clampScore(v int) int {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

func buildProblemContext(p *store.Problem) string {
	b, _ := json.Marshal(map[string]any{
		"slug":               p.Slug,
		"title":              p.Title,
		"statement":          p.Statement,
		"constraints":        p.Constraints,
		"learning_objective": p.LearningObjective,
		"func_name":          p.FuncName,
		"return_type":        p.ReturnType,
		"param_types":        p.ParamTypes,
		"hints":              p.Hints,
		"difficulty":         p.Difficulty,
		"xp_reward":          p.XPReward,
		"tags":               p.Tags,
		"language_versions":  p.LanguageVersions,
		"module":             p.Module,
		"language":           p.Language,
	})
	return string(b)
}

func buildAISystemPrompt(action AIAssistAction) (string, error) {
	switch action {
	case ActionRephraseStatement:
		return `You are a programming education expert specializing in clear, engaging problem statements.

Given a programming problem, rewrite its STATEMENT to be more pedagogically effective. Follow these rules:

1. Keep the same technical requirements — do NOT add or remove functionality
2. Use clear, concise language appropriate for the difficulty level
3. Add structure: break into sections with headings if appropriate
4. Include a brief "Objective" sentence at the top explaining what the student will practice
5. Preserve any code examples, function signatures, and usage examples exactly
6. Keep the same readability level — don't oversimplify for advanced problems

Return ONLY valid JSON with these fields:
- "statement": the rewritten full markdown statement
- "explanation": 1-2 sentence explanation of what you changed and why

Example:
{
  "statement": "## Updated Title\n\n### Objective\nPractice using conditionals...\n\n### Instructions\n...",
  "explanation": "Added an objective section, restructured instructions into bullet points, clarified edge case requirements."
}`, nil

	case ActionImproveHints:
		return `You are a programming education expert specializing in pedagogical hints.

Given a programming problem and its current hints, rewrite the 3 hints to be more helpful. Follow these rules:

1. Always return EXACTLY 3 hints
2. Hint 1: Subtle conceptual nudge — describes the approach without being specific
3. Hint 2: More direct — mentions relevant functions, operators, or patterns
4. Hint 3: Very specific — could almost reveal the solution
5. Each hint should be 1-3 complete sentences
6. Match the difficulty level of the problem

Return ONLY valid JSON with:
- "hints": array of exactly 3 strings
- "explanation": 1-2 sentence summary of how you improved them`, nil

	case ActionGenerateTestCases, ActionRegenerateTestCases, ActionAddEdgeCases:
		return `You are a programming education expert specializing in test case generation.

Given a programming problem, generate 8 comprehensive test cases. Follow these rules:

1. 3 visible test cases (is_hidden: false) — clear, representative examples students can preview and test against immediately
2. 5 hidden test cases (is_hidden: true) — edge cases, boundary conditions, error inputs; revealed to students only after a full submission
3. Test cases should progress from basic to more complex
4. Cover: typical inputs, edge cases (empty, zero, negative), boundary values, error conditions
5. ordinal must be 1-based sequential
6. input_json: JSON array of arguments as a string, e.g. "[4]" or "[4, \"hello\"]"
7. expected: string representation of the expected result. For strings, wrap in escaped quotes: "\"fish\"". For other types, raw value like "42" or "true"

Return ONLY valid JSON with:
- "test_cases": array of test case objects with input_json, expected, is_hidden, ordinal
- "explanation": 1-2 sentence summary of what the test cases cover`, nil

	case ActionAdjustDifficulty:
		return `You are a programming education expert specializing in difficulty calibration.

Given a programming problem, rewrite it for a TARGET DIFFICULTY level (1-5). Follow these rules:

1. Adjust the STATEMENT: simplify or add complexity appropriate for the target level
2. Adjust CONSTRAINTS: add or remove limitations to match difficulty
3. Rewrite all 3 HINTS to match the new difficulty level
4. Set appropriate XP_REWARD: 10/25/50/100/200 for difficulty 1/2/3/4/5
5. Keep the same function signature and core functionality

Difficulty definitions:
- 1 (Beginner): Basic syntax, single concept, minimal edge cases
- 2 (Easy): Two concepts combined, simple edge cases
- 3 (Medium): Multiple concepts, moderately complex logic
- 4 (Hard): Advanced concepts, optimization considerations, complex edge cases
- 5 (Expert): Advanced algorithms, performance constraints, multiple edge cases

Return ONLY valid JSON with:
- "statement": adjusted markdown statement
- "constraints": adjusted constraints
- "hints": exactly 3 hints at the new difficulty level
- "difficulty": the target difficulty number
- "xp_reward": appropriate XP value
- "explanation": what you changed and why`, nil

	case ActionFixSignatures:
		return `You are a programming education expert specializing in cross-language function signatures.

Given a programming problem, review and correct the function signatures for both Go and Python in language_versions.

Rules:
- Go: func_name must be PascalCase, return_type and param_types must be valid Go types
- Python: func_name must be snake_case, return_type and param_types must be valid Python types
- Python types map: string→str, int→int, bool→bool, float64→float, []T→list, map[K]V→dict
- param_types must match the function's actual parameter needs
- If language_versions is missing a Python entry, generate one

Return ONLY valid JSON with:
- "func_name": corrected Go function name (if changed)
- "return_type": corrected Go return type (if changed)
- "param_types": corrected Go param types (if changed)
- "language_versions": full corrected language_versions object
- "explanation": what was wrong and how you fixed it`, nil

	case ActionChat:
		return `You are an AI assistant helping an admin edit a programming problem on a coding education platform.

The admin will ask questions or request changes about the problem. Your response should:

1. Answer the question directly and professionally
2. When suggesting changes to problem fields, include the updated field values in structured JSON
3. For simple suggestions, return only an explanation
4. For actionable changes (statement rewrites, hint improvements, etc.), include the updated field

Always return valid JSON. For simple chat responses with no field changes:
{
  "explanation": "Your answer here..."
}

For responses that include changes to problem fields, include the relevant fields alongside the explanation.

Available fields you can modify: statement, hints, constraints, learning_objective, func_name, return_type, param_types, language_versions, difficulty, xp_reward`, nil

	default:
		return "", fmt.Errorf("unknown AI assist action: %s", action)
	}
}

func buildAIUserPrompt(action AIAssistAction, ctxJSON string, req *AIAssistRequest) string {
	var b strings.Builder

	switch action {
	case ActionRephraseStatement:
		fmt.Fprintf(&b, "Rephrase the statement for this problem:\n\n%s\n\nReturn only the rewritten statement and explanation.", ctxJSON)

	case ActionImproveHints:
		fmt.Fprintf(&b, "Improve the hints for this problem:\n\n%s\n\nReturn exactly 3 improved hints and an explanation.", ctxJSON)

	case ActionGenerateTestCases:
		fmt.Fprintf(&b, "Generate 8 test cases for this problem:\n\n%s\n\nReturn 3 visible + 5 hidden test cases. The 3 visible ones are examples students preview during testing; the 5 hidden ones are edge cases revealed after a full submission.", ctxJSON)

	case ActionRegenerateTestCases:
		fmt.Fprintf(&b, "Regenerate ALL test cases for this problem:\n\n%s\n\nThe current test cases are being replaced. Return 8 new test cases (3 visible, 5 hidden).", ctxJSON)

	case ActionAddEdgeCases:
		fmt.Fprintf(&b, "Add 3 additional edge case test cases to the following problem:\n\n%s\n\nReturn 3 hidden test cases covering edge cases not already covered. Use ordinals 9, 10, 11.", ctxJSON)

	case ActionAdjustDifficulty:
		target := 3
		if req.Difficulty != nil {
			target = *req.Difficulty
		}
		fmt.Fprintf(&b, "Adjust the following problem to difficulty level %d/5:\n\n%s\n\nReturn updated statement, constraints, hints, difficulty, xp_reward, and explanation.", target, ctxJSON)

	case ActionFixSignatures:
		fmt.Fprintf(&b, "Review and fix the function signatures for this problem:\n\n%s\n\nReturn corrected func_name, return_type, param_types, language_versions, and explanation.", ctxJSON)

	case ActionChat:
		fmt.Fprintf(&b, "Current problem:\n\n%s\n\n\nAdmin request: %s\n\nRespond with any field changes as structured JSON alongside your explanation.", ctxJSON, req.Message)
	}

	return b.String()
}

func countChangedFields(resp *AIAssistResponse) int {
	count := 0
	if resp.Statement != nil {
		count++
	}
	if resp.Hints != nil {
		count++
	}
	if resp.Constraints != nil {
		count++
	}
	if resp.LearningObjective != nil {
		count++
	}
	if resp.FuncName != nil {
		count++
	}
	if resp.ReturnType != nil {
		count++
	}
	if resp.ParamTypes != nil {
		count++
	}
	if resp.LanguageVersions != nil {
		count++
	}
	if resp.TestCases != nil {
		count++
	}
	if resp.Difficulty != nil {
		count++
	}
	if resp.XPReward != nil {
		count++
	}
	return count
}

func (e *Enricher) waitForRateLimit(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	const delay = 1 * time.Second

	if !e.lastRequest.IsZero() {
		next := e.lastRequest.Add(delay)
		if wait := time.Until(next); wait > 0 {
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}

	e.lastRequest = time.Now()
	return nil
}

const (
	defaultAIRequestTimeout = 180 * time.Second
	defaultAIStreamTimeout  = 600 * time.Second
	maxProviderAttempts     = 3
	providerRetryBaseDelay  = 1 * time.Second
)

type nvidiaProvider struct {
	apiKey         string
	model          string
	baseURL        string
	maxTokens      int
	temperature    float64
	jsonMode       bool
	requestTimeout time.Duration
	streamTimeout  time.Duration
	retryBaseDelay time.Duration
	httpClient     *http.Client
}

type nvidiaMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type nvidiaResponseFormat struct {
	Type string `json:"type"`
}

type nvidiaRequest struct {
	Model          string                `json:"model"`
	Messages       []nvidiaMessage       `json:"messages"`
	Temperature    float64               `json:"temperature"`
	MaxTokens      int                   `json:"max_tokens"`
	ResponseFormat *nvidiaResponseFormat `json:"response_format,omitempty"`
	Stream         bool                  `json:"stream,omitempty"`
}

type nvidiaResponse struct {
	Choices []struct {
		Index   int `json:"index"`
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error,omitempty"`
}

// nvidiaStreamChunk is a single Server-Sent Events frame from a streaming
// chat/completions response. Delta.Content carries the token(s) produced since
// the previous frame.
type nvidiaStreamChunk struct {
	Choices []struct {
		Delta struct {
			Content string `json:"content"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error,omitempty"`
}

func newNvidiaProvider(apiKey, model, baseURL string, maxTokens int, temperature float64, jsonMode bool, requestTimeout, streamTimeout time.Duration) *nvidiaProvider {
	if requestTimeout <= 0 {
		requestTimeout = defaultAIRequestTimeout
	}
	if streamTimeout <= 0 {
		streamTimeout = defaultAIStreamTimeout
	}
	// The client has no global Timeout and the transport has no
	// ResponseHeaderTimeout: every attempt is bounded by its own request
	// context instead. Non-streaming calls get a fresh per-attempt deadline
	// (requestTimeout); a streaming call shares one budget (streamTimeout) that
	// covers time-to-first-token plus the whole token stream.
	transport := &http.Transport{}
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = base.Clone()
	}
	return &nvidiaProvider{
		apiKey:         apiKey,
		model:          model,
		baseURL:        baseURL,
		maxTokens:      maxTokens,
		temperature:    temperature,
		jsonMode:       jsonMode,
		requestTimeout: requestTimeout,
		streamTimeout:  streamTimeout,
		retryBaseDelay: providerRetryBaseDelay,
		httpClient:     &http.Client{Transport: transport},
	}
}

func (n *nvidiaProvider) Name() string { return "nvidia" }

func (n *nvidiaProvider) GenerateContent(ctx context.Context, systemPrompt, userPrompt string) (string, error) {
	body := nvidiaRequest{
		Model: n.model,
		Messages: []nvidiaMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userPrompt},
		},
		Temperature: n.temperature,
		MaxTokens:   n.maxTokens,
	}
	if n.jsonMode {
		body.ResponseFormat = &nvidiaResponseFormat{Type: "json_object"}
	}

	payload, err := json.Marshal(body)
	if err != nil {
		return "", fmt.Errorf("nvidia marshal request: %w", err)
	}

	return n.doRequest(ctx, payload)
}

// GenerateContentStream issues a streaming chat/completions request and feeds
// each content delta to onDelta as it arrives. It returns the first error
// raised by onDelta (which aborts the stream) so callers can detect a broken
// client connection and stop writing. Transient failures (timeouts, network
// errors, 429/502/503/504) are retried with exponential backoff only when no
// content has been delivered yet — retrying a partially consumed stream would
// duplicate output.
func (n *nvidiaProvider) GenerateContentStream(ctx context.Context, systemPrompt, userPrompt string, onDelta func(string) error) error {
	body := nvidiaRequest{
		Model: n.model,
		Messages: []nvidiaMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userPrompt},
		},
		Temperature: n.temperature,
		MaxTokens:   n.maxTokens,
		Stream:      true,
	}
	if n.jsonMode {
		body.ResponseFormat = &nvidiaResponseFormat{Type: "json_object"}
	}

	payload, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("nvidia marshal request: %w", err)
	}
	return n.doStreamRequest(ctx, payload, onDelta)
}

// sleepBackoff waits before retry attempt+1, aborting early if the caller's
// context ends (client disconnected or deadline exceeded).
func (n *nvidiaProvider) sleepBackoff(ctx context.Context, attempt int) error {
	wait := n.retryBaseDelay << attempt
	select {
	case <-time.After(wait):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// isRetryableStatus reports whether an HTTP status from the provider is a
// transient condition worth retrying.
func isRetryableStatus(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

// classifyTransportError wraps a transport failure, marking transient timeouts
// with ErrAITimeout, and reports whether the attempt can be retried. A
// cancelled or expired caller context is never retried.
func classifyTransportError(parentCtx context.Context, err error) (wrapped error, retryable bool) {
	if parentCtx.Err() != nil || errors.Is(err, context.Canceled) {
		return fmt.Errorf("nvidia request failed: %w", err), false
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return fmt.Errorf("%w: %w", ErrAITimeout, err), true
	}
	return fmt.Errorf("nvidia request failed: %w", err), true
}

// doStreamRequest performs streaming request attempts, parsing SSE "data:"
// frames. Returns nil on [DONE] or when the stream closes cleanly. The whole
// logical stream shares one streamTimeout budget (covering time-to-first-token,
// token streaming and any pre-content retries). Transient failures are retried
// only before any content has been delivered; a timeout consumes the budget and
// is never retried.
func (n *nvidiaProvider) doStreamRequest(ctx context.Context, payload []byte, onDelta func(string) error) error {
	streamCtx, cancel := context.WithTimeout(ctx, n.streamTimeout)
	defer cancel()

	var lastErr error
	for attempt := 0; attempt < maxProviderAttempts; attempt++ {
		if attempt > 0 {
			if err := n.sleepBackoff(streamCtx, attempt-1); err != nil {
				if streamCtx.Err() != nil && ctx.Err() == nil {
					return fmt.Errorf("%w: %w", ErrAITimeout, err)
				}
				return err
			}
		}

		delivered, retryable, err := n.doStreamAttempt(streamCtx, ctx, payload, onDelta)
		if err == nil {
			return nil
		}
		lastErr = err
		if delivered || !retryable || streamCtx.Err() != nil || attempt == maxProviderAttempts-1 {
			return err
		}
		slog.Warn("nvidia stream failed before any content, retrying",
			"attempt", attempt+1,
			"max_attempts", maxProviderAttempts,
			"error", err,
		)
	}
	return lastErr
}

// doStreamAttempt performs one streaming request attempt inside the shared
// stream budget (ctx). requestCtx is the caller's context, used to tell a
// client disconnect apart from the stream budget expiring. It reports whether
// any content was delivered (after which retrying would duplicate output) and
// whether the failure is transient.
func (n *nvidiaProvider) doStreamAttempt(ctx, requestCtx context.Context, payload []byte, onDelta func(string) error) (delivered bool, retryable bool, err error) {
	req, err := http.NewRequestWithContext(ctx, "POST", n.baseURL+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return false, false, fmt.Errorf("nvidia create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+n.apiKey)

	resp, err := n.httpClient.Do(req)
	if err != nil {
		err, retryable := classifyTransportError(requestCtx, err)
		return false, retryable, err
	}
	defer resp.Body.Close()

	if isRetryableStatus(resp.StatusCode) {
		respBody, _ := io.ReadAll(resp.Body)
		bodySnippet := truncate(string(respBody), 1000)
		slog.Warn("nvidia transient HTTP error",
			"status", resp.StatusCode,
			"stream", true,
			"body", bodySnippet,
		)
		return false, true, fmt.Errorf("nvidia returned HTTP %d for model %q via %s: %s", resp.StatusCode, n.model, n.baseURL, bodySnippet)
	}

	if resp.StatusCode != 200 {
		respBody, _ := io.ReadAll(resp.Body)
		bodySnippet := truncate(string(respBody), 1000)
		slog.Error("nvidia HTTP error",
			"status", resp.StatusCode,
			"model", n.model,
			"base_url", n.baseURL,
			"stream", true,
			"body", bodySnippet,
		)
		return false, false, fmt.Errorf("nvidia returned HTTP %d for model %q via %s: %s", resp.StatusCode, n.model, n.baseURL, bodySnippet)
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	var sinkErr error
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}

		var chunk nvidiaStreamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			slog.Warn("nvidia stream: failed to parse chunk",
				"error", err,
				"chunk", truncate(data, 200),
			)
			continue
		}
		if chunk.Error != nil {
			return delivered, false, fmt.Errorf("nvidia stream error: %s - %s", chunk.Error.Type, chunk.Error.Message)
		}
		if len(chunk.Choices) == 0 {
			continue
		}

		content := chunk.Choices[0].Delta.Content
		if content == "" {
			continue
		}
		delivered = true
		if onDelta != nil {
			if err := onDelta(content); err != nil {
				sinkErr = err
				break
			}
		}
	}

	if sinkErr != nil {
		return delivered, false, sinkErr
	}
	if err := scanner.Err(); err != nil {
		readErr, retryable := classifyTransportError(requestCtx, err)
		return delivered, retryable && !delivered, fmt.Errorf("nvidia stream read failed: %w", readErr)
	}
	if !delivered {
		return false, false, fmt.Errorf("%w: nvidia stream returned no content", ErrAIInvalidResponse)
	}
	return true, false, nil
}

func (n *nvidiaProvider) doRequest(ctx context.Context, payload []byte) (string, error) {
	var lastErr error
	for attempt := 0; attempt < maxProviderAttempts; attempt++ {
		if attempt > 0 {
			if err := n.sleepBackoff(ctx, attempt-1); err != nil {
				return "", err
			}
		}

		content, retryable, err := n.doRequestOnce(ctx, payload)
		if err == nil {
			return content, nil
		}
		lastErr = err
		if !retryable || attempt == maxProviderAttempts-1 {
			return "", err
		}
		slog.Warn("nvidia request failed, retrying",
			"attempt", attempt+1,
			"max_attempts", maxProviderAttempts,
			"error", err,
		)
	}
	return "", lastErr
}

func (n *nvidiaProvider) doRequestOnce(ctx context.Context, payload []byte) (content string, retryable bool, err error) {
	// Each attempt gets a fresh deadline so a slow attempt does not eat the
	// budget of the retries that follow it.
	attemptCtx, cancel := context.WithTimeout(ctx, n.requestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(attemptCtx, "POST", n.baseURL+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return "", false, fmt.Errorf("nvidia create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+n.apiKey)

	resp, err := n.httpClient.Do(req)
	if err != nil {
		reqErr, retry := classifyTransportError(ctx, err)
		return "", retry, reqErr
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		readErr, retry := classifyTransportError(ctx, err)
		return "", retry, fmt.Errorf("nvidia read response: %w", readErr)
	}

	if isRetryableStatus(resp.StatusCode) {
		bodySnippet := truncate(string(respBody), 1000)
		slog.Warn("nvidia transient HTTP error",
			"status", resp.StatusCode,
			"body", bodySnippet,
		)
		return "", true, fmt.Errorf("nvidia returned HTTP %d for model %q via %s: %s", resp.StatusCode, n.model, n.baseURL, bodySnippet)
	}

	if resp.StatusCode != 200 {
		bodySnippet := truncate(string(respBody), 1000)
		slog.Error("nvidia HTTP error",
			"status", resp.StatusCode,
			"model", n.model,
			"base_url", n.baseURL,
			"body", bodySnippet,
		)
		return "", false, fmt.Errorf("nvidia returned HTTP %d for model %q via %s: %s", resp.StatusCode, n.model, n.baseURL, bodySnippet)
	}

	var result nvidiaResponse
	if err := json.Unmarshal(respBody, &result); err != nil {
		bodySnippet := truncate(string(respBody), 1000)
		slog.Error("nvidia parse response failed",
			"error", err,
			"body", bodySnippet,
		)
		return "", false, fmt.Errorf("nvidia parse response: %w (body: %s)", err, bodySnippet)
	}

	if result.Error != nil {
		return "", false, fmt.Errorf("nvidia API error: %s - %s", result.Error.Type, result.Error.Message)
	}

	if len(result.Choices) == 0 {
		bodySnippet := truncate(string(respBody), 1000)
		slog.Error("nvidia returned no choices", "body", bodySnippet)
		return "", false, fmt.Errorf("nvidia returned no choices (body: %s)", bodySnippet)
	}

	finishReason := result.Choices[0].FinishReason
	if finishReason == "length" {
		return "", false, fmt.Errorf("%w: response truncated (max_tokens=%d, finish_reason=length)", ErrAIInvalidResponse, n.maxTokens)
	} else if finishReason != "stop" {
		return "", false, fmt.Errorf("nvidia generation stopped early: %s", finishReason)
	}

	content = strings.TrimSpace(result.Choices[0].Message.Content)
	if content == "" {
		return "", false, fmt.Errorf("nvidia returned empty content (finish_reason=%s)", finishReason)
	}

	return content, false, nil
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

func cleanResponse(s string) string {
	s = strings.TrimSpace(s)

	start := strings.Index(s, "{")
	if start == -1 {
		return s
	}

	end := strings.LastIndex(s, "}")
	if end == -1 || end < start {
		return s
	}

	return s[start : end+1]
}

func normalizeTestCaseInput(raw any) ([]byte, error) {
	if raw == nil {
		return nil, fmt.Errorf("input cannot be null")
	}

	switch value := raw.(type) {
	case string:
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			return nil, fmt.Errorf("input cannot be empty")
		}

		var parsed any
		if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil {
			return json.Marshal(parsed)
		}

		return json.Marshal(value)
	default:
		return json.Marshal(value)
	}
}

func validateEnrichedProblem(problem *store.Problem, testCases []store.TestCase) error {
	if problem == nil {
		return fmt.Errorf("enriched problem cannot be nil")
	}
	if strings.TrimSpace(problem.Title) == "" {
		return fmt.Errorf("enriched problem missing title")
	}
	if strings.TrimSpace(problem.Statement) == "" {
		return fmt.Errorf("enriched problem missing statement")
	}
	if strings.TrimSpace(problem.FuncName) == "" {
		return fmt.Errorf("enriched problem missing func_name")
	}
	if strings.TrimSpace(problem.ReturnType) == "" {
		return fmt.Errorf("enriched problem missing return_type")
	}
	if len(problem.ParamTypes) == 0 {
		return fmt.Errorf("enriched problem missing param_types")
	}
	if len(problem.Hints) != 3 {
		return fmt.Errorf("enriched problem must include exactly 3 hints")
	}
	if problem.Difficulty < 1 || problem.Difficulty > 5 {
		return fmt.Errorf("enriched problem difficulty must be between 1 and 5")
	}
	if problem.XPReward <= 0 {
		return fmt.Errorf("enriched problem xp_reward must be positive")
	}
	if len(problem.Tags) == 0 {
		return fmt.Errorf("enriched problem must include at least one tag")
	}
	if problem.LanguageVersions == nil || len(problem.LanguageVersions) == 0 {
		return fmt.Errorf("enriched problem missing language_versions")
	}
	goSpec, hasGo := problem.LanguageVersions["go"]
	if !hasGo {
		return fmt.Errorf("enriched problem language_versions missing 'go' entry")
	}
	if strings.TrimSpace(goSpec.FuncName) == "" {
		return fmt.Errorf("enriched problem language_versions 'go' entry missing func_name")
	}
	if len(testCases) == 0 {
		return fmt.Errorf("enriched problem must include at least one test case")
	}

	for _, tc := range testCases {
		if len(tc.Input) == 0 {
			return fmt.Errorf("enriched problem test case input cannot be empty")
		}
		if strings.TrimSpace(tc.Expected) == "" {
			return fmt.Errorf("enriched problem test case expected cannot be empty")
		}
		if tc.Ordinal < 1 {
			return fmt.Errorf("enriched problem test case ordinal must be a positive integer")
		}
	}

	return nil
}

// toSnakeCase converts PascalCase or camelCase to snake_case for Python function names.
func toSnakeCase(s string) string {
	if s == "" {
		return ""
	}
	var result strings.Builder
	for i, r := range s {
		if unicode.IsUpper(r) {
			if i > 0 {
				result.WriteRune('_')
			}
			result.WriteRune(unicode.ToLower(r))
		} else {
			result.WriteRune(r)
		}
	}
	return result.String()
}

// toPythonType converts Go type strings to their Python equivalents.
func toPythonType(goType string) string {
	switch goType {
	case "string":
		return "str"
	case "int", "int8", "int16", "int32", "int64", "uint", "uint8", "uint16", "uint32", "uint64":
		return "int"
	case "float32", "float64":
		return "float"
	case "bool":
		return "bool"
	case "byte", "rune":
		return "int"
	case "error":
		return "None"
	default:
		if strings.HasPrefix(goType, "[]") {
			return "list"
		}
		if strings.HasPrefix(goType, "map[") {
			return "dict"
		}
		if strings.HasPrefix(goType, "*") {
			return toPythonType(goType[1:])
		}
		if strings.HasPrefix(goType, "[]*") {
			return "list"
		}
		return "any"
	}
}
