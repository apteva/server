package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	spec "github.com/apteva/app-sdk/agentsystem"
)

func chatPicture(t *testing.T, name string, bg color.RGBA, left bool) spec.Upload {
	t.Helper()
	picture := image.NewRGBA(image.Rect(0, 0, 320, 200))
	draw.Draw(picture, picture.Bounds(), image.NewUniform(bg), image.Point{}, draw.Src)
	x := 228
	if left {
		x = 28
	}
	draw.Draw(picture, image.Rect(x, 68, x+64, 132), image.White, image.Point{}, draw.Src)
	var b bytes.Buffer
	if err := png.Encode(&b, picture); err != nil {
		t.Fatal(err)
	}
	return spec.Upload{Filename: name, MIMEType: "image/png", Data: b.Bytes()}
}

func postChatPictures(t *testing.T, s *Server, pid string, agent, user int64, alias, conversation string, uploads []spec.Upload) spec.Interaction {
	t.Helper()
	body := struct {
		spec.Input
		Uploads []spec.Upload `json:"uploads"`
	}{spec.Input{Action: "receive", Agent: alias, Conversation: conversation, Key: "pictures-" + itoa64(agent), Message: "Look at the two attached pictures directly. For each in upload order give the background color and whether the white square is left or right. Use only what is visible, without file tools. Reply in this format: color side, color side."}, uploads}
	raw := chatRequest(t, s, pid, agent, user, "interactions", "", systemJSON(body), 200)
	var got spec.Interaction
	if json.Unmarshal([]byte(raw), &got) != nil || len(got.Files) != len(uploads) || strings.Contains(raw, "base64,") {
		t.Fatal("missing or non-reference attachment in chat history")
	}
	return got
}

func TestNativeChatImageDelivery(t *testing.T) {
	s, pid, _, a, _, wire := runtimeFixture(t)
	s.agents.systemProbeOnce.Do(func() { s.agents.systemProbe.Features = []string{"chat_image_previews"} })
	conversation := newTestChat(t, s, pid, a.ID, 1, "Pictures")
	first := chatPicture(t, "first.png", color.RGBA{R: 240, A: 255}, true)
	second := chatPicture(t, "second.png", color.RGBA{G: 240, A: 255}, false)
	files := []spec.Upload{first, {Filename: "notes.txt", MIMEType: "text/plain", Data: []byte("only through the tool")}, {Filename: "bad.png", MIMEType: "image/png", Data: []byte("invalid")}, second}
	got := postChatPictures(t, s, pid, a.ID, 1, "manager", conversation, files)
	if len(wire.calls) != 1 {
		t.Fatal("expected a single delivery")
	}
	event := wire.calls[0]
	for _, f := range got.Files {
		if !strings.Contains(event, f.Ref) {
			t.Fatal("lost file handle")
		}
	}
	// Reload from the database, as redelivery after a restart does.
	row, err := s.store.interaction(pid, got.ID)
	if err != nil {
		t.Fatal(err)
	}
	projected, err := s.store.chatEventMessage(t.Context(), pid, &row, "hello")
	if err != nil {
		t.Fatal(err)
	}
	parts, ok := projected.([]map[string]any)
	if !ok || len(parts) != 3 || parts[0]["type"] != "text" {
		t.Fatal("expected text and exactly two images")
	}
	for i, f := range []spec.Upload{first, second} {
		url := "data:image/png;base64," + base64.StdEncoding.EncodeToString(f.Data)
		if !strings.Contains(event, url) || parts[i+1]["image_url"].(map[string]string)["url"] != url || parts[i+1]["optional_image"] != true {
			t.Fatal("image missing, out of order or not optional")
		}
	}
	if again := postChatPictures(t, s, pid, a.ID, 1, "manager", conversation, files); again.ID != got.ID || len(wire.calls) != 1 {
		t.Fatal("retry redelivered photos")
	}
	for _, change := range []func(*interactionRow){
		func(x *interactionRow) { x.state.ChatPreviews = false },
		func(x *interactionRow) { x.Files = x.Files[1:3] }, func(x *interactionRow) { x.Files = []spec.File{{MIMEType: "image/png", Size: maxReadImage + 1}} },
	} {
		x := row
		change(&x)
		if msg, e := s.store.chatEventMessage(t.Context(), pid, &x, "hello"); e != nil || msg != "hello" {
			t.Fatal("unexpected preview or error", e)
		}
	}
	unrelated := row
	unrelated.ID = "unrelated"
	if _, e := s.store.chatEventMessage(t.Context(), pid, &unrelated, "hello"); e == nil {
		t.Fatal("read an image belonging to another message")
	}
}

func TestChatImageEventSize(t *testing.T) {
	s, pid, _, a, _, wire := runtimeFixture(t)
	s.agents.systemProbeOnce.Do(func() { s.agents.systemProbe.Features = []string{"chat_image_previews"} })
	pic := chatPicture(t, "photo.png", color.RGBA{R: 220, A: 255}, true)
	// Two full-size previews still leave room in the Core request. The
	// third file must remain addressable even though it cannot fit inline.
	data := make([]byte, maxReadImage)
	copy(data, pic.Data)
	uploads := []spec.Upload{
		{Filename: "a.png", MIMEType: "image/png", Data: data},
		{Filename: "b.png", MIMEType: "image/png", Data: data}, pic,
	}
	got := postChatPictures(t, s, pid, a.ID, 1, "manager", "", uploads)
	if len(wire.calls) != 1 || strings.Count(wire.calls[0], "data:image/png;base64,") != 2 ||
		!strings.Contains(wire.calls[0], got.Files[2].Ref) || len(wire.calls[0]) >= 16<<20 {
		t.Fatal("incorrect image budget or missing handle")
	}
}

func TestChatImagesOlderCore(t *testing.T) {
	s, pid, _, a, _, wire := runtimeFixture(t)
	pic := chatPicture(t, "photo.png", color.RGBA{B: 240, A: 255}, false)
	got := postChatPictures(t, s, pid, a.ID, 1, "manager", "", []spec.Upload{pic})
	if len(wire.calls) != 1 || strings.Contains(wire.calls[0], "base64,") || !strings.Contains(wire.calls[0], got.Files[0].Ref) {
		t.Fatal("old Core should receive only the handle")
	}
}

func TestNativeChatImagesRealCodex(t *testing.T) {
	requireRealLLMTests(t)
	core := findCoreBinary(t)
	token, account := proactivityCodexCredentials(t)
	model := os.Getenv("APTEVA_CHAT_MODEL")
	if model == "" {
		model = "gpt-6.2-sol"
	}
	state := map[string]any{"auth": map[string]any{"type": providerAuthTypeDeviceCode, "provider": openAICodexAuthProvider, "mode": "chatgpt", "source": "env"}, "credentials": map[string]any{"access_token": token}, "account": map[string]any{"chatgpt_account_id": account}, "runtime": map[string]any{"base_url": openAICodexBackendAPIBaseURL}, "model_large": model, "model_medium": model, "model_small": model}
	s, u, a := setupRealServerWithProviderState(t, core, "Viewer", "Describe pictures briefly. Do not take external actions.", 15, "llm", "OpenAI Codex", state)
	s.agents.AuthorizeMCPConfig = s.authorizeRuntimeMCPs
	p, err := s.store.CreateProject(u, "Chat pictures", "", "")
	if err != nil {
		t.Fatal(err)
	}
	pid := p.ID
	a.ProjectID = pid
	if _, err = s.store.dbExec("UPDATE agents SET project_id=? WHERE id=?", pid, a.ID); err != nil {
		t.Fatal(err)
	}
	st, err := s.store.deliveryState(pid)
	if err != nil {
		t.Fatal(err)
	}
	configureRealAptevaServerGateway(t, s)
	s.dbPath = filepath.Join(s.dataDir, "apteva.db")
	verify := func(t *testing.T, id int64, alias, conversation string) {
		if !waitForCoreListening(s.agents.GetPort(id), 30*time.Second) {
			t.Fatal("Core did not start")
		}
		events := s.broadcaster.Subscribe(id)
		defer s.broadcaster.Unsubscribe(id, events)
		colors := []color.RGBA{{220, 10, 10, 255}, {0, 0, 255, 255}, {0, 170, 0, 255}, {255, 235, 0, 255}}
		names := []string{"red", "blue", "green", "yellow"}
		var uploads []spec.Upload
		var want []string
		for i, c := range rand.Perm(len(colors))[:2] {
			left := rand.IntN(2) == 0
			side := "right"
			if left {
				side = "left"
			}
			uploads = append(uploads, chatPicture(t, []string{"first.png", "second.png"}[i], colors[c], left))
			want = append(want, names[c], side)
		}
		root := postChatPictures(t, s, pid, id, u, alias, conversation, uploads)
		var reply string
		var replied bool
		for until := time.Now().Add(100 * time.Second); time.Now().Before(until); {
			select {
			case ev := <-events:
				if ev.Type == "tool.call" {
					if bytes.Contains(ev.Data, []byte(systemReadTool)) {
						t.Fatal("model used file reader instead of inline images")
					}
					if bytes.Contains(ev.Data, []byte("system_reply")) {
						replied = true
					}
				}
			case <-time.After(300 * time.Millisecond):
				h, e := s.store.filteredInteractionHistory(t.Context(), pid, root.TraceID, "", id, u, conversation, u)
				if e != nil {
					t.Fatal(e)
				}
				for _, x := range h.Interactions {
					if x.Action == "reply" && x.Parent == root.ID && x.SenderID == id {
						reply = x.Message
					}
				}
				if reply != "" && replied {
					rest := strings.ToLower(reply)
					for _, token := range want {
						var ok bool
						_, rest, ok = strings.Cut(rest, token)
						if !ok {
							t.Fatalf("expected %v in order, got %q", want, reply)
						}
					}
					t.Logf("%s read both pictures without a file tool: %s", model, reply)
					return
				}
			}
		}
		t.Fatalf("no verified reply: %q, system_reply observed=%t", reply, replied)
	}
	t.Run("agent", func(t *testing.T) {
		env, e := s.store.GetAllProviderEnvVars(u, s.secret, pid)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = s.startManagedAgent(a, env, s.GetProviderPool(u, pid)); e != nil {
			t.Fatal(e)
		}
		verify(t, a.ID, st.alias(a.ID), newTestChat(t, s, pid, a.ID, u, "Pictures"))
	})
	t.Run("helper", func(t *testing.T) {
		ensureDefaultHelper(t, s, u)
		helper, e := s.store.GetPlatformHelper(u)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { s.agents.Stop(helper.ID) })
		verify(t, helper.ID, helperAddress(helper.ID), "")
	})
}
