package engine

// forgeclient.go — exported forge REST/SSE/audio client (Herd H6.3).
//
// The voice loop (internal/voice) talks to forge for three things:
// steering the agent conversation (H3.2's forge_conversation
// transport, minus the step scaffolding), STT (the H6.2/H6.3 audio
// proxy POST /v1/audio/transcriptions) and TTS (POST
// /v1/audio/speech). This file exposes exactly that surface on the
// engine package's forgeStepClient so the voice package can reuse the
// exact same addressing, SSE turn-wait and error shapes without the
// workflow-step machinery.
//
// The voice package depends on this; this package knows nothing about
// the voice package (the engine is wired to a VoiceExecutor
// interface at construction — see engine.go), so there is no import
// cycle.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"time"
)

// ForgeClient is a forge REST/SSE/audio client for use outside a
// workflow step (the voice loop is the H6.3 consumer).
type ForgeClient struct {
	rest  *forgeStepClient // REST + SSE, 30 s per-call timeout
	audio *http.Client     // audio calls: STT/TTS can be slower
}

// NewForgeClient builds a client for the given forge base URL
// (http/https, no trailing slash) and sk_forge_ API key.
func NewForgeClient(baseURL, apiKey string) *ForgeClient {
	return &ForgeClient{
		rest:  newForgeStepClient(forgeStepConfig{ForgeURL: baseURL, APIKey: apiKey}),
		audio: &http.Client{Timeout: 90 * time.Second},
	}
}

// ResolveConversation picks the target conversation: a pinned
// conversation_id wins; otherwise the agent's currently active
// conversation; otherwise a freshly created one (mirrors the
// forge_conversation step's resolution order minus fork).
func (f *ForgeClient) ResolveConversation(ctx context.Context, agentID, pinned string) (string, error) {
	if pinned != "" {
		return pinned, nil
	}
	if agentID == "" {
		return "", fmt.Errorf("resolve conversation requires agent_id or a pinned conversation_id")
	}
	_, active, err := f.rest.agentActive(ctx, agentID)
	if err != nil {
		return "", fmt.Errorf("failed to check active conversation for agent %s: %w", agentID, err)
	}
	if active != "" {
		return active, nil
	}
	id, err := f.rest.createConversation(ctx, agentID, "")
	if err != nil {
		return "", fmt.Errorf("failed to create forge conversation: %w", err)
	}
	return id, nil
}

// PostAndWait posts content to a conversation and waits for the turn
// to end (SSE turn_ended + messages-table attach-race fallback — the
// forge_conversation step's exact wait path), returning the turn's
// final assistant text. The content is NOT mule-job-tagged (the
// voice call is the user talking; the mule job is transport, not
// provenance).
func (f *ForgeClient) PostAndWait(ctx context.Context, sessionID, content string, timeout time.Duration) (string, error) {
	lastSeq, err := f.rest.lastMessageSeq(ctx, sessionID)
	if err != nil {
		return "", fmt.Errorf("failed to list forge messages for %s: %w", sessionID, err)
	}
	if err := f.rest.postMessage(ctx, sessionID, content); err != nil {
		return "", fmt.Errorf("failed to post to forge conversation %s: %w", sessionID, err)
	}
	waitSeq, err := f.rest.waitForTurn(ctx, sessionID, lastSeq, time.Now().Add(timeout))
	if err != nil {
		return "", err
	}
	assistant, err := f.rest.latestAssistantAfter(ctx, sessionID, waitSeq)
	if err != nil {
		return "", fmt.Errorf("failed to fetch the turn's assistant output for %s: %w", sessionID, err)
	}
	return assistant, nil
}

// PostMessage posts content to a conversation WITHOUT waiting for the
// turn to end (H6.4 in-turn steer: an overlap utterance lands as the
// agent's next message while its own turn is in flight; the voice
// loop does not block on it and does not TTS-respond to it).
func (f *ForgeClient) PostMessage(ctx context.Context, sessionID, content string) error {
	if err := f.rest.postMessage(ctx, sessionID, content); err != nil {
		return fmt.Errorf("failed to post to forge conversation %s: %w", sessionID, err)
	}
	return nil
}

// RouterRoute is forge's universal-entrypoint answer (POST
// /router/message): which conversation the utterance was dispatched
// to and how it got there.
type RouterRoute struct {
	SessionID   string `json:"session_id"`
	ProfileID   string `json:"profile_id"`
	ProfileName string `json:"profile_name"`
	RoutedTo    string `json:"routed_to"` // "existing" | "new"
	Reason      string `json:"reason"`
	Lane        string `json:"lane"` // cache | laya_session | laya_profile | semantic | llm
	// DecisionID labels the routing_decisions row this verdict landed;
	// confirming it (ConfirmDecision) is what feeds the laya fit corpus.
	DecisionID string `json:"decision_id"`
}

// RouteMessage hands content to forge's universal entrypoint (POST
// /router/message). forge classifies the message (laya System-One
// fast lane → embedding reranker → LLM classifier) and DISPATCHES it
// fire-and-forget to the target conversation — the message is already
// posted when this returns; the caller waits for the turn with
// AwaitTurn, never by re-posting.
func (f *ForgeClient) RouteMessage(ctx context.Context, content string) (*RouterRoute, error) {
	var out RouterRoute
	if err := f.rest.doRequest(ctx, http.MethodPost, "/router/message",
		map[string]string{"content": content}, &out); err != nil {
		return nil, fmt.Errorf("failed to route message via forge router: %w", err)
	}
	if out.SessionID == "" {
		return nil, fmt.Errorf("forge router returned no session_id")
	}
	return &out, nil
}

// ConfirmDecision labels a routing decision (POST
// /router/decision/:id/confirm). This is the ONLY thing that turns
// router traffic into the laya fit corpus: forge's fit_export.py
// exports rows where confirmed IS NOT NULL. Fire-and-forget from the
// voice loop — a lost label must never fail a call.
func (f *ForgeClient) ConfirmDecision(ctx context.Context, decisionID string, correct bool) error {
	if decisionID == "" {
		return nil
	}
	path := "/router/decision/" + url.PathEscape(decisionID) + "/confirm"
	if err := f.rest.doRequest(ctx, http.MethodPost, path,
		map[string]bool{"correct": correct}, nil); err != nil {
		return fmt.Errorf("failed to confirm routing decision %s: %w", decisionID, err)
	}
	return nil
}

// AskResult is forge's POST /router/ask (quick chat) response: the
// ask-class answer — routed to a project, answered with one tool-less
// completion, no session created — plus the routing_decisions row id
// for the 👍/👎 confirm loop.
type AskResult struct {
	Answer      string `json:"answer"`
	ProfileName string `json:"profile_name"`
	Lane        string `json:"lane"`
	DecisionID  string `json:"decision_id"`
}

// Ask runs a quick-chat question through the forge message router
// (POST /router/ask). Like RouteMessage it is the router's decision
// path; unlike RouteMessage it creates no session — the answer comes
// back inline. The optional 👍/👎 lands via ConfirmDecision.
func (f *ForgeClient) Ask(ctx context.Context, content string) (*AskResult, error) {
	var out AskResult
	if err := f.rest.doRequest(ctx, http.MethodPost, "/router/ask",
		map[string]string{"content": content}, &out); err != nil {
		return nil, fmt.Errorf("quick chat failed via forge router: %w", err)
	}
	if out.Answer == "" {
		return nil, fmt.Errorf("forge router returned no answer")
	}
	return &out, nil
}

// ProfileRef is the minimal forge profile shape the voice router needs
// to resolve a spoken project name to a profile id.
type ProfileRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ListProfiles fetches the caller-visible profiles (GET /profiles,
// wrapped {"profiles": […]}). The voice router uses it for the
// "no, in <project> …" correction grammar.
func (f *ForgeClient) ListProfiles(ctx context.Context) ([]ProfileRef, error) {
	var out struct {
		Profiles []ProfileRef `json:"profiles"`
	}
	if err := f.rest.doRequest(ctx, http.MethodGet, "/profiles", nil, &out); err != nil {
		return nil, fmt.Errorf("failed to list forge profiles: %w", err)
	}
	return out.Profiles, nil
}

// CreateSessionForProfile opens a fresh conversation on a chosen
// profile (the correction path: the router guessed wrong, the caller
// pinned the right project). Tolerates both {"id":…} and
// {"session":{"id":…}} response shapes.
func (f *ForgeClient) CreateSessionForProfile(ctx context.Context, profileID string) (string, error) {
	var out map[string]interface{}
	if err := f.rest.doRequest(ctx, http.MethodPost, "/sessions",
		map[string]string{"profile_id": profileID}, &out); err != nil {
		return "", fmt.Errorf("failed to create session on profile %s: %w", profileID, err)
	}
	if id, ok := out["id"].(string); ok && id != "" {
		return id, nil
	}
	if s, ok := out["session"].(map[string]interface{}); ok {
		if id, ok := s["id"].(string); ok && id != "" {
			return id, nil
		}
	}
	return "", fmt.Errorf("forge session response carried no id")
}

// LastMessageSeq is the session's current high-water message sequence
// (the pre-turn boundary for AwaitTurn after a router dispatch).
func (f *ForgeClient) LastMessageSeq(ctx context.Context, sessionID string) (int, error) {
	return f.rest.lastMessageSeq(ctx, sessionID)
}

// AwaitTurn waits for a turn that was started by someone ELSE (the
// router dispatched it — this call never posted the content) and
// returns the turn's final assistant text. Same SSE wait path as
// PostAndWait (turn_ended + messages-table fallback), minus the post.
func (f *ForgeClient) AwaitTurn(ctx context.Context, sessionID string, sinceSeq int, timeout time.Duration) (string, error) {
	waitSeq, err := f.rest.waitForTurn(ctx, sessionID, sinceSeq, time.Now().Add(timeout))
	if err != nil {
		return "", err
	}
	assistant, err := f.rest.latestAssistantAfter(ctx, sessionID, waitSeq)
	if err != nil {
		return "", fmt.Errorf("failed to fetch the routed turn's assistant output for %s: %w", sessionID, err)
	}
	return assistant, nil
}

// Transcribe sends 16 kHz mono s16le PCM bytes wrapped as WAV to forge's
// STT proxy (POST /v1/audio/transcriptions — the same multipart shape
// the H6.2 mobile voice input and the forge web UI send) and returns
// the transcript text.
func (f *ForgeClient) Transcribe(ctx context.Context, wav []byte, filename string) (string, error) {
	if filename == "" {
		filename = "utterance.wav"
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		return "", fmt.Errorf("failed to create multipart file part: %w", err)
	}
	if _, err := fw.Write(wav); err != nil {
		return "", fmt.Errorf("failed to write multipart file part: %w", err)
	}
	for field, value := range map[string]string{
		"model":           "parakeet",
		"response_format": "json",
	} {
		if err := mw.WriteField(field, value); err != nil {
			return "", fmt.Errorf("failed to write multipart field %s: %w", field, err)
		}
	}
	if err := mw.Close(); err != nil {
		return "", fmt.Errorf("failed to close multipart writer: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		f.rest.baseURL+"/v1/audio/transcriptions", &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+f.rest.apiKey)

	resp, err := f.audio.Do(req)
	if err != nil {
		return "", fmt.Errorf("forge STT request failed: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("failed to read forge STT response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("forge STT %s returned %d: %s",
			"/v1/audio/transcriptions", resp.StatusCode, truncateForError(string(data)))
	}
	// Parakeet's shape: {"text": "..."}.
	var out struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", fmt.Errorf("failed to parse forge STT response: %w", err)
	}
	return out.Text, nil
}

// Speech synthesizes text to audio via forge's TTS proxy (POST
// /v1/audio/speech — the OpenAI-compatible shape the forge web UI
// sends). It returns the audio bytes and the response Content-Type
// (the voice loop streams whatever the backend returned; v1 requests
// response_format=pcm).
func (f *ForgeClient) Speech(ctx context.Context, text, voice, responseFormat string) (contentType string, data []byte, err error) {
	payload, err := json.Marshal(map[string]interface{}{
		"model":           "kokoro",
		"input":           text,
		"voice":           voice,
		"response_format": responseFormat,
		"speed":           1,
	})
	if err != nil {
		return "", nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		f.rest.baseURL+"/v1/audio/speech", bytes.NewReader(payload))
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+f.rest.apiKey)

	resp, err := f.audio.Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("forge TTS request failed: %w", err)
	}
	defer resp.Body.Close()
	data, err = io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return "", nil, fmt.Errorf("failed to read forge TTS response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", nil, fmt.Errorf("forge TTS /v1/audio/speech returned %d: %s", resp.StatusCode, truncateForError(string(data)))
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/octet-stream"
	}
	return ct, data, nil
}
