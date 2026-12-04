// Quick chat — the ask-class companion to the voice router, exposed
// for clients that can only reach mule (the ranch mobile app).
//
// POST /api/v1/ask         {content, workflow_id?}
// POST /api/v1/ask/confirm {decision_id, correct}
//
// Both proxy straight to forge's router (/router/ask,
// /router/decision/:id/confirm) using the credentials carried by the
// router-mode voice_call step — the same single source of truth the
// voice loop uses (a step with type "voice_call" and config.mode ==
// "router"). The phone never learns the forge URL or key; mule stays
// the one API surface the app speaks.
//
// The answer creates NO session: forge answers with one tool-less
// completion on the routed project's model and records a
// routing_decisions row; 👍/👎 flows back via /ask/confirm into the
// same laya fit corpus as the voice label harvest.

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/mule-ai/mule/internal/api"
	"github.com/mule-ai/mule/internal/engine"
)

// routerForgeClient resolves the forge credentials from the router
// mode voice_call step. When workflowID is set only that workflow is
// consulted; otherwise the first router-mode step found wins.
func (h *apiHandler) routerForgeClient(r *http.Request, workflowID string) (*engine.ForgeClient, error) {
	wfs, err := h.workflowMgr.ListWorkflows(r.Context())
	if err != nil {
		return nil, fmt.Errorf("failed to list workflows: %w", err)
	}
	for _, wf := range wfs {
		if workflowID != "" && wf.ID != workflowID {
			continue
		}
		steps, err := h.store.ListWorkflowSteps(r.Context(), wf.ID)
		if err != nil {
			continue
		}
		for _, st := range steps {
			if st.StepType != "voice_call" {
				continue
			}
			mode, _ := st.Config["mode"].(string)
			if mode != "router" {
				continue
			}
			forgeURL, _ := st.Config["forge_url"].(string)
			apiKey, _ := st.Config["api_key"].(string)
			if strings.TrimSpace(forgeURL) == "" || strings.TrimSpace(apiKey) == "" {
				return nil, fmt.Errorf("router workflow %s step %s missing forge_url/api_key", wf.ID, st.ID)
			}
			return engine.NewForgeClient(strings.TrimRight(forgeURL, "/"), apiKey), nil
		}
	}
	return nil, fmt.Errorf("no router-mode voice_call workflow found (seed one: a voice_call step with config.mode=\"router\", forge_url and api_key)")
}

// askHandler: POST /api/v1/ask — quick chat via the forge message
// router. Open to any valid key (like /policies/evaluate: a read-ish
// query, not a workflow/agent-class write).
func (h *apiHandler) askHandler(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Content    string `json:"content"`
		WorkflowID string `json:"workflow_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		api.HandleError(w, fmt.Errorf("invalid request body: %w", err), http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Content) == "" {
		api.HandleError(w, fmt.Errorf("content is required"), http.StatusBadRequest)
		return
	}
	client, err := h.routerForgeClient(r, req.WorkflowID)
	if err != nil {
		api.HandleError(w, err, http.StatusNotFound)
		return
	}
	res, err := client.Ask(r.Context(), req.Content)
	if err != nil {
		api.HandleError(w, err, http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

// askConfirmHandler: POST /api/v1/ask/confirm — 👍/👎 on the routing
// behind the last answer.
func (h *apiHandler) askConfirmHandler(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DecisionID string `json:"decision_id"`
		Correct    *bool  `json:"correct"`
		WorkflowID string `json:"workflow_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		api.HandleError(w, fmt.Errorf("invalid request body: %w", err), http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.DecisionID) == "" || req.Correct == nil {
		api.HandleError(w, fmt.Errorf("decision_id and correct are required"), http.StatusBadRequest)
		return
	}
	client, err := h.routerForgeClient(r, req.WorkflowID)
	if err != nil {
		api.HandleError(w, err, http.StatusNotFound)
		return
	}
	if err := client.ConfirmDecision(r.Context(), req.DecisionID, *req.Correct); err != nil {
		api.HandleError(w, err, http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
}
