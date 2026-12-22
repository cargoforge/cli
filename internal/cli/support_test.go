package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

const ticketID = "33333333-aaaa-4bbb-8ccc-444444444444"

func supportFlagOn(f *fakeAPI, on bool) {
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{"cli_support_tickets": on}, "early_access": false,
	})
}

func ticketJSON(status string, messages ...map[string]any) map[string]any {
	if messages == nil {
		messages = []map[string]any{}
	}
	return map[string]any{
		"id": ticketID, "subject": "Can't reach my app", "status": status,
		"category": "technical", "topic": nil, "project_id": projectID, "project_name": "shop",
		"created_at": "2026-12-22T10:00:00Z", "last_message_at": "2026-12-22T11:00:00Z",
		"closed_at": nil, "messages": messages,
	}
}

// formOf parses the multipart body the CLI sent: text fields, and file
// name to contents.
func formOf(t *testing.T, f *fakeAPI, key, contentType string) (map[string]string, map[string]string) {
	t.Helper()
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		t.Fatalf("content type %q: %v", contentType, err)
	}
	r := multipart.NewReader(bytes.NewReader(f.bodies[key]), params["boundary"])
	fields, files := map[string]string{}, map[string]string{}
	for {
		part, err := r.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(part)
		if part.FileName() != "" {
			if part.FormName() != "files" {
				t.Errorf("file sent as %q, want files", part.FormName())
			}
			files[part.FileName()] = string(data)
		} else {
			fields[part.FormName()] = string(data)
		}
	}
	return fields, files
}

func TestSupportWaitsForItsFlag(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	supportFlagOn(f, false)

	r := testApp(t, t.TempDir(), "", "support", "ls")

	if r.code == 0 || !strings.Contains(r.err.String(), "still rolling out") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if f.called("GET /support/tickets") {
		t.Error("listed tickets with the flag off")
	}
}

func TestSupportOpenSendsAFormWithTheProjectAndAttachments(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	supportFlagOn(f, true)
	f.json("GET /projects", 200, []map[string]any{{"id": projectID, "name": "shop", "status": "active"}})
	var contentType string
	f.on("POST /support/tickets", func(w http.ResponseWriter, r *http.Request) {
		contentType = r.Header.Get("Content-Type")
		writeJSON(w, 201, ticketJSON("open"))
	})
	dir := t.TempDir()
	writeFile(t, dir, "app.log", "boom\n")

	r := testApp(t, dir, "", "support", "open", "--subject", "Can't reach my app",
		"-m", "It answers 502 since this morning.", "--project", "shop", "--attach", filepath.Join(dir, "app.log"))

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	fields, files := formOf(t, f, "POST /support/tickets", contentType)
	if fields["subject"] != "Can't reach my app" || fields["category"] != "technical" || fields["project_id"] != projectID {
		t.Errorf("fields: %v", fields)
	}
	if _, ok := fields["topic"]; ok {
		t.Errorf("a technical ticket was sent a topic: %v", fields)
	}
	if !strings.HasPrefix(fields["body"], "It answers 502 since this morning.") || !strings.Contains(fields["body"], "Sent with cargoforge-cli/") {
		t.Errorf("body: %q", fields["body"])
	}
	if files["app.log"] != "boom\n" {
		t.Errorf("files: %v", files)
	}
	if !strings.Contains(r.out.String(), "Opened ticket 33333333: Can't reach my app (Technical · shop).") {
		t.Errorf("output:\n%s", r.out.String())
	}
}

func TestSupportOpenWorksOutTheCategoryFromTheTopic(t *testing.T) {
	for _, tc := range []struct {
		category, topic, project string
		wantCat, wantTopic       string
		wantErr                  string
	}{
		{topic: "invoices", wantCat: "billing", wantTopic: "invoices"},
		{topic: "bug-report", project: "shop", wantCat: "other", wantTopic: "bug_report"},
		{topic: "spend-cap-increase", wantCat: "billing", wantTopic: "spend_cap"},
		{category: "billing", topic: "other", wantCat: "billing", wantTopic: "other"},
		{wantCat: "technical"},
		{topic: "other", wantErr: "needs --category"},
		{category: "billing", wantErr: "needs --topic"},
		{topic: "invoices", project: "shop", wantErr: "--project goes with"},
		{category: "technical", topic: "api", wantErr: "has no --topic"},
		{topic: "nope", wantErr: "unknown --topic"},
	} {
		cat, top, err := supportCategory(tc.category, tc.topic, tc.project != "")
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%+v: err %v, want %q", tc, err, tc.wantErr)
			}
			continue
		}
		if err != nil || cat != tc.wantCat || top != tc.wantTopic {
			t.Errorf("%+v: got %q %q %v", tc, cat, top, err)
		}
	}
}

func TestSupportOpenReadsTheMessageFromStdin(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	supportFlagOn(f, true)
	var contentType string
	f.on("POST /support/tickets", func(w http.ResponseWriter, r *http.Request) {
		contentType = r.Header.Get("Content-Type")
		writeJSON(w, 201, ticketJSON("open"))
	})

	r := testApp(t, t.TempDir(), "Line one\nLine two\n", "support", "open", "--subject", "Hi", "--message-file", "-")

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	fields, _ := formOf(t, f, "POST /support/tickets", contentType)
	if !strings.HasPrefix(fields["body"], "Line one\nLine two\n\n--\nSent with") {
		t.Errorf("body: %q", fields["body"])
	}
}

func TestSupportOpenWithoutAMessageFailsWhenNoOneCanType(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	supportFlagOn(f, true)

	r := testApp(t, t.TempDir(), "", "support", "open", "--subject", "Hi")

	if r.code == 0 || !strings.Contains(r.err.String(), "--message") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}

func TestSupportListsOpenTicketsAndShowsOneByPrefix(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	supportFlagOn(f, true)
	closed := ticketJSON("closed")
	closed["id"] = "99999999-aaaa-4bbb-8ccc-444444444444"
	closed["subject"] = "Old one"
	f.json("GET /support/tickets", 200, []map[string]any{ticketJSON("waiting"), closed})
	f.json("GET /support/tickets/"+ticketID, 200, ticketJSON("waiting",
		map[string]any{"id": "m1", "from_staff": false, "author": "you@example.com", "body": "It's down.",
			"created_at": "2026-12-22T10:00:00Z", "attachments": []map[string]any{
				{"id": "a1", "filename": "app.log", "content_type": "text/plain", "size_bytes": 2048}}},
		map[string]any{"id": "m2", "from_staff": true, "author": "CargoForge support", "body": "Fixed, can you check?",
			"created_at": "2026-12-22T11:00:00Z", "attachments": []map[string]any{}},
	))

	ls := testApp(t, t.TempDir(), "", "support")
	if ls.code != 0 {
		t.Fatalf("exit %d: %s", ls.code, ls.err.String())
	}
	if !strings.Contains(ls.out.String(), "33333333  waiting on you") || strings.Contains(ls.out.String(), "Old one") {
		t.Errorf("ls:\n%s", ls.out.String())
	}
	all := testApp(t, t.TempDir(), "", "support", "ls", "--all")
	if !strings.Contains(all.out.String(), "Old one") {
		t.Errorf("ls --all:\n%s", all.out.String())
	}

	show := testApp(t, t.TempDir(), "", "support", "show", "3333")
	if show.code != 0 {
		t.Fatalf("exit %d: %s", show.code, show.err.String())
	}
	for _, want := range []string{"Can't reach my app (Technical · shop)", "--- CargoForge support", "Fixed, can you check?", "[attached: app.log"} {
		if !strings.Contains(show.out.String(), want) {
			t.Errorf("show lacks %q:\n%s", want, show.out.String())
		}
	}
}

func TestSupportReplyAndClose(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	supportFlagOn(f, true)
	f.json("GET /support/tickets/"+ticketID, 200, ticketJSON("waiting"))
	var contentType string
	f.on("POST /support/tickets/"+ticketID+"/messages", func(w http.ResponseWriter, r *http.Request) {
		contentType = r.Header.Get("Content-Type")
		writeJSON(w, 201, ticketJSON("open"))
	})
	f.json("POST /support/tickets/"+ticketID+"/close", 200, ticketJSON("closed"))

	reply := testApp(t, t.TempDir(), "", "support", "reply", ticketID, "-m", "Works now, thanks!")
	if reply.code != 0 {
		t.Fatalf("exit %d: %s", reply.code, reply.err.String())
	}
	fields, files := formOf(t, f, "POST /support/tickets/"+ticketID+"/messages", contentType)
	if fields["body"] != "Works now, thanks!" || len(files) != 0 {
		t.Errorf("reply sent %v %v", fields, files)
	}

	closeRun := testApp(t, t.TempDir(), "", "support", "close", ticketID)
	if closeRun.code != 0 || !strings.Contains(closeRun.out.String(), "Closed ticket 33333333") {
		t.Fatalf("exit %d: %s%s", closeRun.code, closeRun.out.String(), closeRun.err.String())
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
