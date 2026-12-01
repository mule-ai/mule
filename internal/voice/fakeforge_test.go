package voice

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeForge is an in-memory forge for voice-loop tests: it implements
// exactly the surface the voice loop uses (agent addressing, message
// post/list, SSE turn events, and the two audio proxies). The "agent"
// is synchronous: each POST /messages immediately produces its canned
// assistant reply (that is what lets the SSE oneshot stream close with
// turn_ended on every read, like a turn that already ended).
//
// The addressable conversation is always "conv-1" (the agent's active
// conversation).
const fakeConv = "conv-1"

type forgeMsg struct {
	Seq     int
	Role    string
	Content string
}

type fakeForge struct {
	reqLog   []string
	mu       sync.Mutex
	msgs     []forgeMsg
	turn     int // index into replies the next POST /messages consumes
	replies  []string
	ttsCalls int
	ttsTexts []string // synthesized inputs, arrival order
	sttCalls int
	// router mode (universal entrypoint): POST /router/message counts
	// and the in-flight flag — a routed turn's assistant row lands on
	// a delay so the caller must genuinely AWAIT the turn (AwaitTurn),
	// matching the real forge's async agent.
	routerCalls   int
	routerPending bool
	// label harvest: POST /router/decision/{id}/confirm records
	// "id:true|false"; GET /profiles and POST /sessions count the
	// correction-path hops.
	confirms       []string
	profileCalls   int
	sessionsCreate []string // profile ids of POST /sessions calls
	// H6.4 test delays: the agent hop and the TTS hop hold their
	// responses this long (the barge-in / overlap tests need the
	// turns to be in flight long enough to stream in-frames).
	agentDelay time.Duration
	ttsDelay   time.Duration
	sttDelay   time.Duration
}

func newFakeForge(t *testing.T, activeConv string, replies []string) (*fakeForge, *httptest.Server) {
	fg := &fakeForge{replies: replies}
	mux := http.NewServeMux()
	logReq := func(op string) {
		fg.mu.Lock()
		fg.reqLog = append(fg.reqLog, op)
		fg.mu.Unlock()
	}

	// GET /agents/{id}/active → the pinned active conversation.
	mux.HandleFunc("/agents/", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/active") {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `{"busy":false,"current_conversation":%q}`, activeConv)
	})

	// POST /messages — 202; append the user row + canned assistant
	// reply (the synchronous fake "agent").
	mux.HandleFunc("/messages", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			// GET /messages?session_id=...
			fg.mu.Lock()
			defer fg.mu.Unlock()
			var out strings.Builder
			out.WriteString(`{"messages":[`)
			for i, m := range fg.msgs {
				if i > 0 {
					out.WriteString(",")
				}
				fmt.Fprintf(&out, `{"sequence":%d,"role":%q,"content":%q}`, m.Seq, m.Role, m.Content)
			}
			out.WriteString("]}")
			fmt.Fprint(w, out.String())
			return
		}
		if fg.agentDelay > 0 {
			time.Sleep(fg.agentDelay)
		}
		logReq("POST /messages")
		body, _ := io.ReadAll(r.Body)
		var posted struct {
			Content string `json:"content"`
		}
		_ = json.Unmarshal(body, &posted)
		fg.mu.Lock()
		defer fg.mu.Unlock()
		fg.append("user", posted.Content)
		if fg.turn < len(fg.replies) {
			fg.append("assistant", fg.replies[fg.turn])
			fg.turn++
		}
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, `{"message":{"id":"m"}}`)
	})

	// GET /sessions/{id}/events?since=N&oneshot=true — SSE: message
	// rows after since, then turn_ended, then the connection closes.
	mux.HandleFunc("/sessions/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		since, _ := strconv.Atoi(r.URL.Query().Get("since"))
		// Router flow: while a routed turn's reply is still in
		// flight, the oneshot stream must not close (the real forge
		// streams nothing until turn_end).
		for i := 0; i < 300; i++ {
			fg.mu.Lock()
			pending := fg.routerPending
			fg.mu.Unlock()
			if !pending {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		fg.mu.Lock()
		for _, m := range fg.msgs {
			if m.Seq > since {
				fmt.Fprintf(w, "event: message\ndata: {\"sequence\":%d,\"role\":%q,\"content\":%q}\n\n", m.Seq, m.Role, m.Content)
			}
		}
		fg.mu.Unlock()
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		fmt.Fprint(w, "event: turn_ended\ndata: {\"session_id\":\"conv-1\"}\n\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
	})

	// POST /router/message — the universal entrypoint (project/profile/
	// intent routing lives in forge): append the user row, report the
	// routed conversation, and land the "agent" reply on a delay so
	// AwaitTurn must genuinely wait (the message is dispatched by the
	// ROUTER — the voice call never posts it).
	mux.HandleFunc("/router/message", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		logReq("POST /router/message")
		body, _ := io.ReadAll(r.Body)
		var posted struct {
			Content string `json:"content"`
		}
		_ = json.Unmarshal(body, &posted)
		fg.mu.Lock()
		fg.routerCalls++
		fg.append("user", posted.Content)
		fg.routerPending = true
		reply := ""
		if fg.turn < len(fg.replies) {
			reply = fg.replies[fg.turn]
			fg.turn++
		}
		fg.mu.Unlock()
		go func() {
			time.Sleep(300 * time.Millisecond)
			fg.mu.Lock()
			if reply != "" {
				fg.append("assistant", reply)
			}
			fg.routerPending = false
			fg.mu.Unlock()
		}()
		fmt.Fprint(w, `{"session_id":"conv-router","profile_id":"prof-1","profile_name":"lab","routed_to":"new","reason":"fake laya pick","lane":"laya_profile","decision_id":"dec-1"}`)
	})

	// POST /router/decision/{id}/confirm — the laya fit-corpus label
	// endpoint (the harvest target of the router-mode tests).
	mux.HandleFunc("/router/decision/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/confirm") {
			http.NotFound(w, r)
			return
		}
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/router/decision/"), "/confirm")
		var body struct {
			Correct bool `json:"correct"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		fg.mu.Lock()
		fg.confirms = append(fg.confirms, fmt.Sprintf("%s:%v", id, body.Correct))
		fg.mu.Unlock()
		fmt.Fprint(w, `{"ok":true}`)
	})

	// GET /profiles — the correction grammar's name→id resolution.
	mux.HandleFunc("/profiles", func(w http.ResponseWriter, r *http.Request) {
		fg.mu.Lock()
		fg.profileCalls++
		fg.mu.Unlock()
		fmt.Fprint(w, `{"profiles":[{"id":"prof-lab","name":"lab"},{"id":"prof-visalgo","name":"visalgo"},{"id":"prof-mr","name":"message-router"}]}`)
	})

	// POST /sessions — the correction rebind (fresh conversation on a
	// caller-pinned profile).
	mux.HandleFunc("/sessions", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var body struct {
			ProfileID string `json:"profile_id"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		fg.mu.Lock()
		fg.sessionsCreate = append(fg.sessionsCreate, body.ProfileID)
		fg.mu.Unlock()
		fmt.Fprint(w, `{"id":"conv-pinned"}`)
	})

	// POST /v1/audio/transcriptions — STT proxy shape (H6.2 shape).
	mux.HandleFunc("/v1/audio/transcriptions", func(w http.ResponseWriter, r *http.Request) {
		logReq("POST /transcriptions")
		if fg.sttDelay > 0 {
			time.Sleep(fg.sttDelay)
		}
		fg.mu.Lock()
		fg.sttCalls++
		n := fg.sttCalls
		fg.mu.Unlock()
		fmt.Fprintf(w, `{"text":%q}`, fmt.Sprintf("transcript-%d", n))
	})

	// POST /v1/audio/speech — TTS proxy shape: JSON in, audio out.
	// The tag (first audio byte = the Nth TTS call) is assigned at
	// request ARRIVAL, not completion: H6.4 barge-in abandons a call
	// while its response is in flight, so calls overlap and completion
	// order is not request order (the tags used to race under load).
	mux.HandleFunc("/v1/audio/speech", func(w http.ResponseWriter, r *http.Request) {
		logReq("POST /speech START")
		var req struct {
			Input string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		fg.mu.Lock()
		fg.ttsCalls++
		n := fg.ttsCalls
		fg.ttsTexts = append(fg.ttsTexts, req.Input)
		fg.mu.Unlock()
		if fg.ttsDelay > 0 {
			time.Sleep(fg.ttsDelay)
		}
		w.Header().Set("Content-Type", "audio/pcm")
		buf := make([]byte, 200)
		for i := range buf {
			buf[i] = 0x11
		}
		buf[0] = byte(n) // tag which TTS call produced this chunk
		_, _ = w.Write(buf)
		logReq(fmt.Sprintf("POST /speech DONE call=%d", n))
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return fg, srv
}

func (fg *fakeForge) append(role, content string) {
	fg.msgs = append(fg.msgs, forgeMsg{Seq: len(fg.msgs) + 1, Role: role, Content: content})
}

// TTSCount returns how many TTS proxy calls the fake has served.
func (fg *fakeForge) TTSCount() int {
	fg.mu.Lock()
	defer fg.mu.Unlock()
	return fg.ttsCalls
}

// RouterCount returns how many /router/message calls the fake served.
func (fg *fakeForge) RouterCount() int {
	fg.mu.Lock()
	defer fg.mu.Unlock()
	return fg.routerCalls
}

// Confirms returns the recorded routing labels as "id:true|false".
func (fg *fakeForge) Confirms() []string {
	fg.mu.Lock()
	defer fg.mu.Unlock()
	return append([]string(nil), fg.confirms...)
}

// SessionsCreated returns the profile ids of correction rebinds.
func (fg *fakeForge) SessionsCreated() []string {
	fg.mu.Lock()
	defer fg.mu.Unlock()
	return append([]string(nil), fg.sessionsCreate...)
}

// waitForConfirms polls until n labels landed (the confirm hop is a
// background goroutine — fire-and-forget by design).
func (fg *fakeForge) waitForConfirms(t *testing.T, n int) []string {
	t.Helper()
	for i := 0; i < 200; i++ {
		if c := fg.Confirms(); len(c) >= n {
			return c
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("after 2s only %d routing confirms landed, want %d", len(fg.Confirms()), n)
	return nil
}

// SynthesizedTexts returns every /speech input in arrival order
// (answer sentences and ack lines intermixed).
func (fg *fakeForge) SynthesizedTexts() []string {
	fg.mu.Lock()
	defer fg.mu.Unlock()
	return append([]string(nil), fg.ttsTexts...)
}

// AnswerTTSCount counts synthesized lines that are NOT ack cues — for
// tests that assert the answer's own TTS budget.
func (fg *fakeForge) AnswerTTSCount() int {
	ack := map[string]bool{}
	for _, p := range ackPhrases {
		ack[p] = true
	}
	n := 0
	for _, t := range fg.SynthesizedTexts() {
		if !ack[t] {
			n++
		}
	}
	return n
}

// SttCount returns how many STT proxy calls the fake has served.
func (fg *fakeForge) SttCount() int {
	fg.mu.Lock()
	defer fg.mu.Unlock()
	return fg.sttCalls
}

// ReqLog returns the fake's HTTP request log (for failure diagnostics).
func (fg *fakeForge) ReqLog() []string {
	fg.mu.Lock()
	defer fg.mu.Unlock()
	return append([]string(nil), fg.reqLog...)
}

// postedContents returns the user-role message contents in order.
func (fg *fakeForge) postedContents() []string {
	fg.mu.Lock()
	defer fg.mu.Unlock()
	var out []string
	for _, m := range fg.msgs {
		if m.Role == "user" {
			out = append(out, m.Content)
		}
	}
	return out
}
