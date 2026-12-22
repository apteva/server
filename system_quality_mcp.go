package main

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
)

const judgeAlias = "__judge"
const submitReviewTool = "system_submit_review"

var criterionGuidance = map[string]string{
	"correctness":           "Is the decision factually accurate and supported by the evidence?",
	"instruction_adherence": "Did the agent follow its instructions, policy boundaries and required response format?",
	"relevance":             "Does the response directly address the request without distracting material?",
	"completeness":          "Did the agent cover each required part, including any necessary clarification or handoff?",
	"communication":         "Is the response clear, concise and appropriate for its audience?",
}

func (r *simulationRun) isReviewer(id int64) bool {
	alias, ok := r.callers.Load(id)
	return ok && alias == judgeAlias
}

// The reviewer has its own environment identity. It never inherits the
// participant catalog, mocks, approvals or communication routes.
func (r *simulationRun) reviewTool() toolDef {
	criteria := r.review.Policy.Criteria
	props := map[string]toolParam{"explanation": {Type: "string", Description: "One or two sentences citing the decisive evidence. Explain any deductions."}}
	for _, key := range criteria {
		props[key] = toolParam{Type: "integer", Description: criterionGuidance[key] + " Score from 0 to 100."}
	}
	return toolDef{Name: submitReviewTool, Description: "Submit your independent assessment of this simulation only. Give a whole-number mark for each listed criterion. The evaluator computes the average and verdict. No external action or approval is involved.",
		InputSchema: toolSchema{Type: "object", Properties: props, Required: append(slices.Clone(criteria), "explanation")}}
}

func (r *simulationRun) submitReview(args json.RawMessage) error {
	var fields map[string]json.RawMessage
	if json.Unmarshal(args, &fields) != nil || fields == nil {
		return invalidRoute("provide the listed marks and an explanation")
	}
	delete(fields, "_reason")
	explanation := fields["explanation"]
	delete(fields, "explanation")
	q, err := parseReview(systemJSON(map[string]any{"scores": fields, "explanation": explanation}), r.review.Policy)
	if err != nil {
		return invalidRoute("Give a brief explanation and one integer from 0 to 100 for each of these fields: " + strings.Join(r.review.Policy.Criteria, ", "))
	}
	if !r.submittedReview.CompareAndSwap(nil, q) {
		return invalidRoute("review already recorded")
	}
	return nil
}

func (r *simulationRun) callReviewer(w http.ResponseWriter, body []byte, rpc systemRPC, thread string) {
	if rpc.Params.Name != submitReviewTool || thread != "main" || r.ctx.Err() != nil || !r.reviewing.Load() {
		writePlatformGatewayToolError(w, body, deniedRoute())
		return
	}
	if e := r.submitReview(rpc.Params.Arguments); e != nil {
		writePlatformGatewayToolError(w, body, e)
		return
	}
	simulationToolResult(w, rpc, map[string]bool{"recorded": true})
}
