package llm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// ExtractedResult is one parsed measurement from a lab PDF.
type ExtractedResult struct {
	TestName       string   `json:"test_name"`
	Value          string   `json:"value"`
	ValueNumeric   *float64 `json:"value_numeric"`
	Unit           *string  `json:"unit"`
	ReferenceRange *string  `json:"reference_range"`
	ReferenceLow   *float64 `json:"reference_low"`
	ReferenceHigh  *float64 `json:"reference_high"`
	Specimen       *string  `json:"specimen"`
	Note           *string  `json:"note"`
}

// ExtractedReport is the full structured extraction of one lab PDF.
type ExtractedReport struct {
	LabName       *string           `json:"lab_name"`
	CollectedDate *string           `json:"collected_date"`
	ReportedDate  *string           `json:"reported_date"`
	Results       []ExtractedResult `json:"results"`
}

// Extractor calls the Anthropic API to turn a lab PDF into structured data.
type Extractor struct {
	client anthropic.Client
}

// NewExtractor builds an Extractor. Extra request options (e.g. a custom base
// URL or HTTP client) can be supplied — tests use this to point at a mock server.
func NewExtractor(apiKey string, opts ...option.RequestOption) *Extractor {
	all := append([]option.RequestOption{option.WithAPIKey(apiKey)}, opts...)
	return &Extractor{client: anthropic.NewClient(all...)}
}

const instructions = `You are a clinical lab report parser. The attached PDF is a laboratory results report.

Extract every individual test result into JSON. Respond with ONLY a single JSON object (no markdown, no code fences, no commentary) matching exactly this shape:

{
  "lab_name": string | null,            // e.g. "Quest Diagnostics", "LabCorp", hospital name
  "collected_date": "YYYY-MM-DD" | null, // specimen collection date
  "reported_date": "YYYY-MM-DD" | null,  // date the report was issued
  "results": [
    {
      "test_name": string,               // the test name exactly as printed
      "value": string,                   // the result value exactly as printed, e.g. "95", "<5", "Negative"
      "value_numeric": number | null,    // numeric value if the result is a plain number, else null
      "unit": string | null,             // e.g. "mg/dL", "%"
      "reference_range": string | null,  // the reference interval exactly as printed, e.g. "70-99", "<150"
      "reference_low": number | null,    // numeric lower bound if present, else null
      "reference_high": number | null,   // numeric upper bound if present, else null
      "specimen": string | null,         // specimen type: "serum", "plasma", "whole blood", "urine", or null if unclear
      "note": string | null              // interpretive comment/note printed for this specific result, else null
    }
  ]
}

Rules:
- Include only actual analyte measurements. Skip headers, patient demographics, page footers, and narrative comments.
- Preserve the exact printed test name; do not normalize it.
- reference_range applies to qualitative results too: capture the expected/normal value when printed (e.g. "Negative", "Non-Reactive", "Not Detected", "Yellow", "Clear"). For these, set reference_low and reference_high to null and put the expected value in reference_range. For numeric results, also set reference_low/high from the interval where possible.
- note: if an interpretive comment or narrative is printed for a specific result (e.g. "No laboratory evidence of syphilis..."), capture its full text verbatim in that result's note. Leave null if there is no per-result comment.
- If a date is ambiguous, prefer the collection date for collected_date.
- For "specimen": use the panel/section context. Urinalysis and urine dipstick or microscopic tests are "urine". CBC and hematology/differential tests are "whole blood". Most chemistry, lipid, thyroid, and immunoassay/serology tests are "serum". Use null only if genuinely unclear.
- If no results are found, return an empty "results" array.`

// streamTimeout bounds a streamed request that arrives without a deadline of
// its own. Streaming gives up the timeout the SDK derives from max_tokens for
// a non-streaming call, and that timeout was the only bound the CLI entry
// points ever had; this restores one of the same order. A server request
// always carries a shorter deadline, which this leaves alone.
const streamTimeout = 10 * time.Minute

// stream runs one request as a stream and returns the accumulated message.
// Extract goes through here rather than Messages.New because the model always
// thinks: the thinking comes out of max_tokens along with the answer, and the
// SDK refuses a non-streaming request whose max_tokens implies more than ten
// minutes of work — about 21k tokens, well below what a long report needs.
func (e *Extractor) stream(ctx context.Context, params anthropic.MessageNewParams) (*anthropic.Message, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, streamTimeout)
		defer cancel()
	}

	st := e.client.Messages.NewStreaming(ctx, params)
	var msg anthropic.Message
	for st.Next() {
		if err := msg.Accumulate(st.Current()); err != nil {
			return nil, err
		}
	}
	if err := st.Err(); err != nil {
		return nil, err
	}
	return &msg, nil
}

// ModelOpus5_6 is Claude Opus 5.6. The SDK has no typed constant for it yet;
// anthropic.Model is a string alias, so the plain id works.
const ModelOpus5_6 anthropic.Model = "claude-opus-5-6"

// checkStop turns a stop reason that carries no usable answer into an error,
// before the text is parsed. what names the operation for the message.
func checkStop(msg *anthropic.Message, what string) error {
	switch msg.StopReason {
	case "refusal":
		return fmt.Errorf("%s declined by the model", what)
	case "schema_enforcement_failed":
		return fmt.Errorf("%s: model could not satisfy the output schema", what)
	case anthropic.StopReasonMaxTokens:
		return fmt.Errorf("%s truncated at the %d-token budget", what, msg.Usage.OutputTokens)
	}
	return nil
}

// messageText concatenates a response's text blocks. Thinking blocks lead the
// content on a model that always thinks, so every reader has to select by type
// rather than take the first block.
func messageText(msg *anthropic.Message) string {
	var sb strings.Builder
	for _, block := range msg.Content {
		if t, ok := block.AsAny().(anthropic.TextBlock); ok {
			sb.WriteString(t.Text)
		}
	}
	return sb.String()
}

// Complete runs a single text prompt and returns the model's text response.
func (e *Extractor) Complete(ctx context.Context, prompt string, maxTokens int64) (string, error) {
	msg, err := e.client.Messages.New(ctx, anthropic.MessageNewParams{
		Model:     ModelOpus5_6,
		MaxTokens: maxTokens,
		Messages: []anthropic.MessageParam{
			anthropic.NewUserMessage(anthropic.NewTextBlock(prompt)),
		},
	})
	if err != nil {
		return "", fmt.Errorf("anthropic completion: %w", err)
	}
	if err := checkStop(msg, "completion"); err != nil {
		return "", err
	}
	return messageText(msg), nil
}

// Extract parses a PDF's bytes into an ExtractedReport.
func (e *Extractor) Extract(ctx context.Context, pdf []byte) (*ExtractedReport, error) {
	b64 := base64.StdEncoding.EncodeToString(pdf)

	msg, err := e.stream(ctx, anthropic.MessageNewParams{
		Model: ModelOpus5_6,
		// Sized for the thinking, not the answer: the reasoning over a
		// multi-page panel is spent before a single result is written, and a
		// budget that only fits the JSON gets truncated mid-object with
		// nothing to show for the call.
		MaxTokens: 64000,
		Messages: []anthropic.MessageParam{
			anthropic.NewUserMessage(
				anthropic.NewDocumentBlock(anthropic.Base64PDFSourceParam{Data: b64}),
				anthropic.NewTextBlock(instructions),
			),
		},
	})
	if err != nil {
		return nil, fmt.Errorf("anthropic request: %w", err)
	}
	// Without this, a truncated response surfaces as an unbalanced-JSON parse
	// error, which reads like a bad report rather than a budget that ran out.
	if err := checkStop(msg, "extraction"); err != nil {
		return nil, err
	}

	jsonStr, err := extractJSONObject(messageText(msg))
	if err != nil {
		return nil, fmt.Errorf("locate JSON in model output: %w", err)
	}

	var report ExtractedReport
	if err := json.Unmarshal([]byte(jsonStr), &report); err != nil {
		return nil, fmt.Errorf("unmarshal extraction: %w", err)
	}
	return &report, nil
}

// extractJSONObject returns the substring from the first '{' to its matching
// closing '}', tolerating any prose or code fences the model might add.
func extractJSONObject(s string) (string, error) {
	start := strings.IndexByte(s, '{')
	if start < 0 {
		return "", fmt.Errorf("no JSON object found")
	}
	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(s); i++ {
		c := s[i]
		switch {
		case escaped:
			escaped = false
		case c == '\\':
			escaped = true
		case c == '"':
			inString = !inString
		case inString:
			// skip
		case c == '{':
			depth++
		case c == '}':
			depth--
			if depth == 0 {
				return s[start : i+1], nil
			}
		}
	}
	return "", fmt.Errorf("unbalanced JSON object")
}
