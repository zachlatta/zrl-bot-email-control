package mcpserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zachlatta/zrl-bot-email-control/internal/gmailfake"
	"github.com/zachlatta/zrl-bot-email-control/internal/mailbox"
	"github.com/zachlatta/zrl-bot-email-control/internal/recipients"
	"google.golang.org/api/gmail/v1"
)

const bot = "zrl-bot@hackclub.com"

func connect(t *testing.T) (*mcp.ClientSession, *gmailfake.Server) {
	t.Helper()
	fake := gmailfake.New(t, bot)
	allow, _ := recipients.ParseAllowlist("zach@hackclub.com,zach@zachlatta.com")
	service := mailbox.New(mailbox.Config{Address: bot, Allowlist: allow, Gmail: func(context.Context) (*gmail.Service, error) { return fake.Service(t), nil }})
	server := New(service, "test")
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = server.Run(ctx, serverTransport) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "test"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session, fake
}

func call(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool %s: %v", name, err)
	}
	return result
}

func text(result *mcp.CallToolResult) string {
	var parts []string
	for _, content := range result.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			parts = append(parts, text.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func structured(t *testing.T, result *mcp.CallToolResult, into any) {
	t.Helper()
	if result.IsError {
		t.Fatalf("tool error: %s", text(result))
	}
	data, _ := json.Marshal(result.StructuredContent)
	if err := json.Unmarshal(data, into); err != nil {
		t.Fatalf("decode structured content: %v (%s)", err, data)
	}
}

func TestToolCatalog(t *testing.T) {
	session, _ := connect(t)
	tools, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
		if tool.Description == "" {
			t.Errorf("tool %s has no description", tool.Name)
		}
	}
	for _, want := range []string{
		"get_mailbox_info", "search_messages", "search_threads", "get_message", "get_thread", "get_attachment",
		"send_email", "reply_to_message", "forward_message", "check_style",
		"create_draft", "create_reply_draft", "update_draft", "list_drafts", "get_draft", "send_draft", "delete_draft",
		"modify_message_labels", "modify_thread_labels", "archive_messages", "mark_read", "mark_unread",
		"trash_messages", "untrash_messages", "trash_thread", "untrash_thread", "delete_messages_permanently",
		"list_labels", "create_label", "update_label", "delete_label",
		"list_filters", "create_filter", "delete_filter",
	} {
		if !slices.Contains(names, want) {
			t.Errorf("missing tool %s (have %v)", want, names)
		}
	}
	session.InitializeResult()
	if info := session.InitializeResult().ServerInfo; info.Name != "zrl-bot-email-control" {
		t.Errorf("server info = %#v", info)
	}
	if instructions := session.InitializeResult().Instructions; !strings.Contains(instructions, "zach@hackclub.com") || !strings.Contains(instructions, bot) {
		t.Errorf("instructions should name the mailbox and allowlist: %q", instructions)
	}
}

func TestSendToolEnforcesAllowlist(t *testing.T) {
	session, fake := connect(t)
	blocked := call(t, session, "send_email", map[string]any{"to": []string{"someone@example.com"}, "subject": "x", "text": "x"})
	if !blocked.IsError || !strings.Contains(text(blocked), "recipient not allowed") {
		t.Fatalf("send to stranger: error=%v %q", blocked.IsError, text(blocked))
	}
	blocked = call(t, session, "send_email", map[string]any{"to": []string{"zach@hackclub.com"}, "bcc": []string{"spy@example.com"}, "text": "x"})
	if !blocked.IsError || len(fake.Sent()) != 0 {
		t.Fatalf("bcc to stranger not blocked: %q", text(blocked))
	}
	var sent mailbox.SendResult
	structured(t, call(t, session, "send_email", map[string]any{"to": []string{"zach@hackclub.com"}, "subject": "hello", "text": "hi"}), &sent)
	if sent.ID == "" || len(fake.Sent()) != 1 {
		t.Fatalf("send = %#v, delivered %d", sent, len(fake.Sent()))
	}
}

func TestReadArchiveAndAttachmentTools(t *testing.T) {
	session, fake := connect(t)
	png := []byte("\x89PNG\r\n\x1a\nfake")
	id := fake.AddMessage("From: zach@hackclub.com\nTo: zrl-bot@hackclub.com\nSubject: pic\nContent-Type: multipart/mixed; boundary=b\n\n--b\nContent-Type: text/plain\n\nlook\n--b\nContent-Type: image/png\nContent-Disposition: attachment; filename=\"a.png\"\nContent-Transfer-Encoding: base64\n\n"+base64.StdEncoding.EncodeToString(png)+"\n--b--\n", "INBOX", "UNREAD")

	var search mailbox.SearchResult
	structured(t, call(t, session, "search_messages", map[string]any{"query": "pic"}), &search)
	if len(search.Messages) != 1 || search.Messages[0].ID != id {
		t.Fatalf("search = %#v", search)
	}
	var detail mailbox.MessageDetail
	structured(t, call(t, session, "get_message", map[string]any{"message_id": id}), &detail)
	if len(detail.Attachments) != 1 {
		t.Fatalf("detail = %#v", detail)
	}
	attachment := call(t, session, "get_attachment", map[string]any{"message_id": id, "attachment_id": detail.Attachments[0].AttachmentID})
	if attachment.IsError {
		t.Fatal(text(attachment))
	}
	var sawImage bool
	for _, content := range attachment.Content {
		if image, ok := content.(*mcp.ImageContent); ok && image.MIMEType == "image/png" && string(image.Data) == string(png) {
			sawImage = true
		}
	}
	if !sawImage {
		t.Errorf("image attachment not returned as image content: %#v", attachment.Content)
	}

	if result := call(t, session, "mark_read", map[string]any{"message_ids": []string{id}}); result.IsError {
		t.Fatal(text(result))
	}
	if result := call(t, session, "archive_messages", map[string]any{"message_ids": []string{id}}); result.IsError {
		t.Fatal(text(result))
	}
	message, _ := fake.Message(id)
	if slices.Contains(message.LabelIDs, "INBOX") || slices.Contains(message.LabelIDs, "UNREAD") {
		t.Fatalf("labels after archive+read = %v", message.LabelIDs)
	}
	if result := call(t, session, "forward_message", map[string]any{"message_id": id, "to": []string{"zach@zachlatta.com"}}); result.IsError {
		t.Fatal(text(result))
	}
	if raw := string(fake.Sent()[0]); !strings.Contains(raw, "filename=a.png") {
		t.Fatalf("forward lost attachment:\n%s", raw)
	}
}

func TestChunkedAttachmentAndThreadTools(t *testing.T) {
	session, fake := connect(t)
	png := []byte("\x89PNG\r\n\x1a\nfake image bytes")
	id := fake.AddMessage("From: zach@hackclub.com\nTo: zrl-bot@hackclub.com\nSubject: pic\nMessage-ID: <p1@x>\nContent-Type: multipart/mixed; boundary=b\n\n--b\nContent-Type: text/plain\n\nlook\n--b\nContent-Type: image/png\nContent-Disposition: attachment; filename=\"a.png\"\nContent-Transfer-Encoding: base64\n\n"+base64.StdEncoding.EncodeToString(png)+"\n--b--\n", "INBOX")
	message, _ := fake.Message(id)
	fake.AddMessageInThread(message.ThreadID, "From: zach@hackclub.com\nTo: zrl-bot@hackclub.com\nSubject: Re: pic\nContent-Type: text/plain\n\nWell?\n\nOn Sun, Oct 11, 2026 at 9:00 AM Zach <zach@hackclub.com> wrote:\n> look\n", "INBOX")

	var chunk mailbox.AttachmentData
	result := call(t, session, "get_attachment", map[string]any{"message_id": id, "attachment_id": "part:1", "offset": 4, "length": 4})
	structured(t, result, &chunk)
	data, _ := base64.StdEncoding.DecodeString(chunk.DataBase64)
	if string(data) != string(png[4:8]) || chunk.Size != int64(len(png)) || chunk.NextOffset != 8 {
		t.Fatalf("chunk = %+v (%q)", chunk, data)
	}
	for _, content := range result.Content {
		if _, ok := content.(*mcp.ImageContent); ok {
			t.Fatal("a partial image was returned as image content")
		}
	}

	var thread mailbox.ThreadDetail
	structured(t, call(t, session, "get_thread", map[string]any{"thread_id": message.ThreadID}), &thread)
	if got := strings.TrimSpace(thread.Messages[1].Text); got != "Well?" {
		t.Fatalf("get_thread kept the quote: %q", got)
	}
	structured(t, call(t, session, "get_thread", map[string]any{"thread_id": message.ThreadID, "include_quoted": true}), &thread)
	if !strings.Contains(thread.Messages[1].Text, "> look") {
		t.Fatalf("include_quoted dropped the quote: %q", thread.Messages[1].Text)
	}
}

func TestLabelArgumentsAreDocumented(t *testing.T) {
	session, _ := connect(t)
	tools, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if tool.Name != "modify_thread_labels" {
			continue
		}
		raw, _ := json.Marshal(tool.InputSchema)
		var schema struct {
			Properties map[string]struct {
				Description string `json:"description"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"thread_id", "add_labels", "remove_labels"} {
			if schema.Properties[name].Description == "" {
				t.Errorf("modify_thread_labels.%s has no description: %s", name, raw)
			}
		}
		return
	}
	t.Fatal("modify_thread_labels not found")
}

func TestReplyToolArchivesThread(t *testing.T) {
	session, fake := connect(t)
	id := fake.AddMessage("From: zach@hackclub.com\nTo: zrl-bot@hackclub.com\nSubject: task\nMessage-ID: <t1@x>\nContent-Type: text/plain\n\nDo it\n", "INBOX", "UNREAD")

	var sent mailbox.SendResult
	structured(t, call(t, session, "reply_to_message", map[string]any{"message_id": id, "text": "Done.", "archive_thread": true}), &sent)
	if !sent.Archived || len(fake.Sent()) != 1 {
		t.Fatalf("reply = %#v, delivered %d", sent, len(fake.Sent()))
	}
	if message, _ := fake.Message(id); slices.Contains(message.LabelIDs, "INBOX") {
		t.Fatalf("thread not archived: %v", message.LabelIDs)
	}

	stranger := fake.AddMessage("From: someone@example.com\nTo: zrl-bot@hackclub.com\nSubject: hi\nContent-Type: text/plain\n\nhi\n", "INBOX")
	for _, args := range []map[string]any{
		{"to": []string{"spy@example.com"}},
		{"to": []string{"zach@hackclub.com"}, "cc": []string{"spy@example.com"}},
		{"to": []string{"zach@hackclub.com"}, "bcc": []string{"spy@example.com"}},
	} {
		args["message_id"], args["text"], args["archive_thread"] = stranger, "x", true
		if blocked := call(t, session, "reply_to_message", args); !blocked.IsError || len(fake.Sent()) != 1 {
			t.Fatalf("reply %v not blocked: %q, delivered %d", args, text(blocked), len(fake.Sent()))
		}
		if message, _ := fake.Message(stranger); !slices.Contains(message.LabelIDs, "INBOX") {
			t.Fatalf("blocked reply archived the thread: %v", message.LabelIDs)
		}
	}
}

func TestArchiveThreadOnlyOnReplyTool(t *testing.T) {
	session, _ := connect(t)
	tools, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		raw, _ := json.Marshal(tool.InputSchema)
		has := strings.Contains(string(raw), `"archive_thread"`)
		if want := tool.Name == "reply_to_message"; has != want {
			t.Errorf("%s: archive_thread in schema = %v, want %v", tool.Name, has, want)
		}
	}
}

func toolDescription(t *testing.T, session *mcp.ClientSession, name string) string {
	t.Helper()
	tools, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if tool.Name == name {
			return tool.Description
		}
	}
	t.Fatalf("tool %s not found", name)
	return ""
}

func TestReplyToolsSayCcAndBccAdd(t *testing.T) {
	session, _ := connect(t)
	for _, name := range []string{"reply_to_message", "create_reply_draft"} {
		if description := toolDescription(t, session, name); !strings.Contains(description, "cc/bcc add to the default recipients") {
			t.Errorf("%s description does not say cc/bcc add: %q", name, description)
		}
	}
}

func TestReplyToolCcKeepsDefaultTo(t *testing.T) {
	session, fake := connect(t)
	id := fake.AddMessage("From: zach@hackclub.com\nTo: zrl-bot@hackclub.com\nSubject: task\nMessage-ID: <t2@x>\nContent-Type: text/plain\n\nDo it\n", "INBOX")
	var sent mailbox.SendResult
	structured(t, call(t, session, "reply_to_message", map[string]any{"message_id": id, "cc": []string{"zach@zachlatta.com"}, "text": "Done."}), &sent)
	if !slices.Equal(sent.To, []string{"zach@hackclub.com"}) || !slices.Equal(sent.Cc, []string{"zach@zachlatta.com"}) {
		t.Fatalf("reply = %#v", sent)
	}
}

func TestReplyToolIncludesOtherOwnerAddresses(t *testing.T) {
	fake := gmailfake.New(t, bot)
	allow, _ := recipients.ParseAllowlist("owner-a@example.com,owner-b@example.com")
	service := mailbox.New(mailbox.Config{
		Address:        bot,
		Allowlist:      allow,
		OwnerAddresses: []string{"owner-a@example.com", "owner-b@example.com"},
		Gmail:          func(context.Context) (*gmail.Service, error) { return fake.Service(t), nil },
	})
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = New(service, "test").Run(ctx, serverTransport) }()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "test"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })

	if desc := toolDescription(t, session, "reply_to_message"); !strings.Contains(desc, "owner") {
		t.Errorf("reply_to_message description does not mention owner addresses: %q", desc)
	}

	id := fake.AddMessage("From: owner-a@example.com\nTo: "+bot+", owner-b@example.com\nSubject: task\nMessage-ID: <o-mcp@x>\nContent-Type: text/plain\n\nDo it\n", "INBOX")
	var sent mailbox.SendResult
	structured(t, call(t, session, "reply_to_message", map[string]any{"message_id": id, "text": "Done."}), &sent)
	if !slices.Equal(sent.To, []string{"owner-a@example.com", "owner-b@example.com"}) {
		t.Fatalf("reply = %#v", sent)
	}

	var draft mailbox.DraftSummary
	structured(t, call(t, session, "create_reply_draft", map[string]any{"message_id": id, "text": "Draft."}), &draft)
	if draft.To != "owner-a@example.com, owner-b@example.com" {
		t.Fatalf("draft = %#v", draft)
	}
}

func TestGetMessageAcceptsIDAlias(t *testing.T) {
	session, fake := connect(t)
	id := fake.AddMessage("From: zach@hackclub.com\nTo: zrl-bot@hackclub.com\nSubject: alias\nContent-Type: text/plain\n\nhi\n", "INBOX")
	for _, args := range []map[string]any{
		{"id": id},
		{"id": "message:" + id},
		{"message_id": "message:" + id},
		{"id": id, "message_id": id},
	} {
		var message mailbox.MessageDetail
		structured(t, call(t, session, "get_message", args), &message)
		if message.ID != id || message.Subject != "alias" {
			t.Fatalf("get_message %v = %#v", args, message)
		}
	}
	conflict := call(t, session, "get_message", map[string]any{"id": id, "message_id": "other"})
	if !conflict.IsError || !strings.Contains(text(conflict), "id and message_id") {
		t.Fatalf("conflicting ids: error=%v %q", conflict.IsError, text(conflict))
	}
	missing := call(t, session, "get_message", map[string]any{})
	if !missing.IsError || !strings.Contains(text(missing), "message_id is required") {
		t.Fatalf("missing id: error=%v %q", missing.IsError, text(missing))
	}
	warehouse := call(t, session, "get_message", map[string]any{"id": "zrl-bot@hackclub.com|" + id})
	if !warehouse.IsError || !strings.Contains(text(warehouse), "bare Gmail") {
		t.Fatalf("warehouse id: error=%v %q", warehouse.IsError, text(warehouse))
	}
}

// styleSession is connect with zach@hackclub.com style-checked.
func styleSession(t *testing.T) (*mcp.ClientSession, *gmailfake.Server) {
	t.Helper()
	fake := gmailfake.New(t, bot)
	allow, _ := recipients.ParseAllowlist("zach@hackclub.com,zach@zachlatta.com")
	service := mailbox.New(mailbox.Config{Address: bot, Allowlist: allow, StyleChecked: []string{"zach@hackclub.com"}, Gmail: func(context.Context) (*gmail.Service, error) { return fake.Service(t), nil }})
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = New(service, "test").Run(ctx, serverTransport) }()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "test"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session, fake
}

// Each outbound tool refuses an em dash to Zach, sends with style_override,
// and sends a rewrite.
func TestSendToolsRefuseStyleToZach(t *testing.T) {
	for _, tool := range []string{"send_email", "reply_to_message", "forward_message", "send_draft"} {
		t.Run(tool, func(t *testing.T) {
			session, fake := styleSession(t)
			args := func(body, override string) map[string]any {
				args := map[string]any{"text": body}
				switch tool {
				case "send_email":
					args["to"], args["subject"] = []string{"zach@hackclub.com"}, "hi"
				case "reply_to_message":
					args["message_id"] = fake.AddMessage("From: zach@hackclub.com\nTo: "+bot+"\nSubject: Q\nMessage-ID: <q@x>\n\nQ?\n", "INBOX")
				case "forward_message":
					args["message_id"], args["to"] = fake.AddMessage("From: zach@hackclub.com\nTo: "+bot+"\nSubject: Q\nMessage-ID: <q@x>\n\nQ?\n", "INBOX"), []string{"zach@hackclub.com"}
				case "send_draft":
					var draft mailbox.DraftSummary
					structured(t, call(t, session, "create_draft", map[string]any{"to": []string{"zach@hackclub.com"}, "subject": "hi", "text": body}), &draft)
					args = map[string]any{"draft_id": draft.ID}
				}
				if override != "" {
					args["style_override"] = override
				}
				return args
			}

			refused := call(t, session, tool, args("Done — shipped.", ""))
			if !refused.IsError || !strings.Contains(text(refused), "Not sent") || !strings.Contains(text(refused), "em dash") || len(fake.Sent()) != 0 {
				t.Fatalf("em dash: error=%v %q, delivered %d", refused.IsError, text(refused), len(fake.Sent()))
			}

			var sent mailbox.SendResult
			structured(t, call(t, session, tool, args("Done, shipped.", "")), &sent)
			if len(sent.Warnings) != 0 || len(fake.Sent()) != 1 {
				t.Fatalf("rewrite: %#v, delivered %d", sent, len(fake.Sent()))
			}

			sent = mailbox.SendResult{}
			structured(t, call(t, session, tool, args("Ids — 19a2b3c4d5e6f708.", "Zach asked for the ids")), &sent)
			if len(sent.Warnings) != 2 || !strings.Contains(strings.Join(sent.Warnings, " "), "Zach asked for the ids") || len(fake.Sent()) != 2 {
				t.Fatalf("override: %#v, delivered %d", sent, len(fake.Sent()))
			}

			sent = mailbox.SendResult{}
			structured(t, call(t, session, tool, args("Fixed in 4f2a9c1.", "")), &sent)
			if len(sent.Warnings) != 1 || !strings.Contains(sent.Warnings[0], "commit hash") || len(fake.Sent()) != 3 {
				t.Fatalf("warning: %#v, delivered %d", sent, len(fake.Sent()))
			}
		})
	}
}

func TestSendToolStyleIgnoresOtherRecipients(t *testing.T) {
	session, fake := styleSession(t)
	var sent mailbox.SendResult
	structured(t, call(t, session, "send_email", map[string]any{"to": []string{"zach@zachlatta.com"}, "subject": "hi", "text": "Done — shipped. 19a2b3c4d5e6f708"}), &sent)
	if len(sent.Warnings) != 0 || len(fake.Sent()) != 1 {
		t.Fatalf("other recipient: %#v, delivered %d", sent, len(fake.Sent()))
	}
}

// style_override does not get a stranger past the allowlist.
func TestStyleOverrideDoesNotBypassGate(t *testing.T) {
	session, fake := styleSession(t)
	for _, field := range []string{"to", "cc", "bcc"} {
		args := map[string]any{"to": []string{"zach@hackclub.com"}, "subject": "hi", "text": "a — b", "style_override": "Zach asked"}
		args[field] = []string{"someone@example.com"}
		if blocked := call(t, session, "send_email", args); !blocked.IsError || !strings.Contains(text(blocked), "not allowed") {
			t.Fatalf("%s: error=%v %q", field, blocked.IsError, text(blocked))
		}
	}
	if len(fake.Sent()) != 0 {
		t.Fatalf("delivered %d", len(fake.Sent()))
	}
}

func TestCheckStyleTool(t *testing.T) {
	session, fake := styleSession(t)
	var report mailbox.StyleReport
	structured(t, call(t, session, "check_style", map[string]any{"to": []string{"zach@hackclub.com"}, "text": "Done — shipped."}), &report)
	if !report.WouldRefuse || len(report.Findings) != 1 || report.Findings[0].Rule != "em_dash" || !strings.Contains(report.Message, "em dash") {
		t.Fatalf("report = %#v", report)
	}
	report = mailbox.StyleReport{}
	structured(t, call(t, session, "check_style", map[string]any{"text": "Done, shipped."}), &report)
	if report.WouldRefuse || len(report.Findings) != 0 {
		t.Fatalf("clean report = %#v", report)
	}
	if len(fake.Sent()) != 0 {
		t.Fatalf("check_style delivered %d", len(fake.Sent()))
	}
}

// style_override is offered exactly on the tools that send.
func TestStyleOverrideOnlyOnSendTools(t *testing.T) {
	session, _ := connect(t)
	tools, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	sends := []string{"send_email", "reply_to_message", "forward_message", "send_draft"}
	for _, tool := range tools.Tools {
		raw, _ := json.Marshal(tool.InputSchema)
		has := strings.Contains(string(raw), `"style_override"`)
		if want := slices.Contains(sends, tool.Name); has != want {
			t.Errorf("%s: style_override in schema = %v, want %v", tool.Name, has, want)
		}
		if slices.Contains(sends, tool.Name) && (!strings.Contains(tool.Description, "em dash") || !strings.Contains(tool.Description, "check_style")) {
			t.Errorf("%s description does not explain the style check: %q", tool.Name, tool.Description)
		}
	}
	if instructions := session.InitializeResult().Instructions; !strings.Contains(instructions, "refused") || !strings.Contains(instructions, "check_style") {
		t.Errorf("instructions do not explain style refusals: %q", instructions)
	}
}

// Handing Zach a checkout because of a bot check is refused until
// style_override names what the computer-use worker tried, and the tools
// say so.
func TestSendToolsRefuseCheckpointHandoff(t *testing.T) {
	session, fake := styleSession(t)
	body := "Place your order hit the I am human verification checkpoint. You can complete Buy Now directly here."
	refused := call(t, session, "send_email", map[string]any{"to": []string{"zach@hackclub.com"}, "subject": "hi", "text": body})
	if !refused.IsError || !strings.Contains(text(refused), "openai-computer-use") || len(fake.Sent()) != 0 {
		t.Fatalf("handoff: error=%v %q, delivered %d", refused.IsError, text(refused), len(fake.Sent()))
	}
	var sent mailbox.SendResult
	structured(t, call(t, session, "send_email", map[string]any{"to": []string{"zach@hackclub.com"}, "subject": "hi", "text": body, "style_override": "computer-use worker also hit it"}), &sent)
	if len(sent.Warnings) != 1 || len(fake.Sent()) != 1 {
		t.Fatalf("override: %#v, delivered %d", sent, len(fake.Sent()))
	}
	tools, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if slices.Contains([]string{"send_email", "reply_to_message", "forward_message", "send_draft", "check_style"}, tool.Name) && !strings.Contains(tool.Description, "bot check") {
			t.Errorf("%s description does not mention the bot check rule", tool.Name)
		}
	}
	if !strings.Contains(session.InitializeResult().Instructions, "bot check") {
		t.Error("instructions do not mention the bot check rule")
	}
}

func TestSendToolsRefuseBuriedDecision(t *testing.T) {
	session, fake := styleSession(t)
	body := strings.Repeat("detail ", 300) + `Reply "yes" if you want me to proceed.`
	refused := call(t, session, "send_email", map[string]any{"to": []string{"zach@hackclub.com"}, "subject": "Approval", "text": body})
	if !refused.IsError || !strings.Contains(text(refused), "Put the decision first") || len(fake.Sent()) != 0 {
		t.Fatalf("buried decision: error=%v %q, delivered %d", refused.IsError, text(refused), len(fake.Sent()))
	}
	var report mailbox.StyleReport
	structured(t, call(t, session, "check_style", map[string]any{"to": []string{"zach@hackclub.com"}, "text": body}), &report)
	if !report.WouldRefuse || len(report.Findings) != 1 || report.Findings[0].Rule != "buried_decision" {
		t.Fatalf("check_style report = %#v", report)
	}
	var sent mailbox.SendResult
	structured(t, call(t, session, "send_email", map[string]any{"to": []string{"zach@hackclub.com"}, "subject": "Approval", "text": body, "style_override": "full breakdown requested"}), &sent)
	if len(sent.Warnings) != 1 || len(fake.Sent()) != 1 {
		t.Fatalf("override: %#v, delivered %d", sent, len(fake.Sent()))
	}
	tools, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if slices.Contains([]string{"send_email", "reply_to_message", "forward_message", "send_draft", "check_style"}, tool.Name) && !strings.Contains(tool.Description, "buried") {
			t.Errorf("%s description does not mention the buried decision rule", tool.Name)
		}
		if tool.Name == "check_style" {
			raw, _ := json.Marshal(tool.OutputSchema)
			if !strings.Contains(string(raw), "buried_decision") {
				t.Errorf("check_style output schema does not mention buried_decision: %s", raw)
			}
		}
	}
	if !strings.Contains(session.InitializeResult().Instructions, "buried") {
		t.Error("instructions do not mention the buried decision rule")
	}
}

// extractParts returns the text/plain and text/html parts of a raw RFC 5322 message.
func extractParts(t *testing.T, raw []byte) (plain, htmlPart string) {
	t.Helper()
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("parse MIME: %v\n%s", err, raw)
	}
	var walk func(ct string, body io.Reader)
	walk = func(ct string, body io.Reader) {
		mediaType, params, err := mime.ParseMediaType(ct)
		if err != nil {
			mediaType = "text/plain"
		}
		if strings.HasPrefix(mediaType, "multipart/") {
			mr := multipart.NewReader(body, params["boundary"])
			for {
				p, err := mr.NextPart()
				if err != nil {
					return
				}
				walk(p.Header.Get("Content-Type"), p)
			}
		}
		data, err := io.ReadAll(body)
		if err != nil {
			t.Fatal(err)
		}
		switch mediaType {
		case "text/plain":
			plain = string(data)
		case "text/html":
			htmlPart = string(data)
		}
	}
	walk(msg.Header.Get("Content-Type"), msg.Body)
	return plain, htmlPart
}

func TestBodyAliasesInSchema(t *testing.T) {
	session, _ := connect(t)
	tools, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	bodyTools := []string{
		"send_email", "reply_to_message", "forward_message",
		"create_draft", "create_reply_draft", "update_draft", "check_style",
	}
	wantDescs := map[string]string{
		"html_body": "Alias of html; prefer html.",
		"body_html": "Alias of html; prefer html.",
		"text_body": "Alias of text; prefer text.",
		"body_text": "Alias of text; prefer text.",
	}
	for _, tool := range tools.Tools {
		raw, _ := json.Marshal(tool.InputSchema)
		var schema struct {
			Properties map[string]struct {
				Description string `json:"description"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatal(err)
		}
		if _, has := schema.Properties["body_type"]; has {
			t.Errorf("%s must not have body_type in schema", tool.Name)
		}
		isBodyTool := slices.Contains(bodyTools, tool.Name)
		for _, field := range []string{"body", "html_body", "body_html", "text_body", "body_text"} {
			prop, has := schema.Properties[field]
			if has != isBodyTool {
				t.Errorf("%s: %s in schema = %v, want %v", tool.Name, field, has, isBodyTool)
				continue
			}
			if !isBodyTool {
				continue
			}
			if want, ok := wantDescs[field]; ok && prop.Description != want {
				t.Errorf("%s.%s description = %q, want %q", tool.Name, field, prop.Description, want)
			}
			if field == "body" && prop.Description == "" {
				t.Errorf("%s.body has no description", tool.Name)
			}
		}
	}
}

func TestBodyAliasesMatchCanonicalMIME(t *testing.T) {
	for _, tc := range []struct {
		canonical string
		aliases   []string
		value     string
	}{
		{"html", []string{"html_body", "body_html"}, "<p>Hello <b>world</b></p>"},
		{"text", []string{"text_body", "body_text"}, "Hello world"},
	} {
		session, fake := connect(t)
		var base mailbox.SendResult
		structured(t, call(t, session, "send_email", map[string]any{
			"to": []string{"zach@hackclub.com"}, "subject": "alias check", tc.canonical: tc.value,
		}), &base)
		wantPlain, wantHTML := extractParts(t, fake.Sent()[0])

		for _, alias := range tc.aliases {
			t.Run(alias, func(t *testing.T) {
				s, f := connect(t)
				var res mailbox.SendResult
				structured(t, call(t, s, "send_email", map[string]any{
					"to": []string{"zach@hackclub.com"}, "subject": "alias check", alias: tc.value,
				}), &res)
				if len(f.Sent()) != 1 {
					t.Fatalf("sent %d, want 1", len(f.Sent()))
				}
				gotPlain, gotHTML := extractParts(t, f.Sent()[0])
				if gotPlain != wantPlain || gotHTML != wantHTML {
					t.Errorf("%s MIME parts = (%q, %q), want (%q, %q)", alias, gotPlain, gotHTML, wantPlain, wantHTML)
				}
			})
		}
	}
}

func TestBodyAliasAutoDetectsHTMLOrText(t *testing.T) {
	t.Run("html tags", func(t *testing.T) {
		for _, value := range []string{
			"<p>Hi</p>",
			"Hi<br/>there",
			`<a href="https://example.com">link</a>`,
			"<div>Hi</div>",
		} {
			session, fake := connect(t)
			var res mailbox.SendResult
			structured(t, call(t, session, "send_email", map[string]any{
				"to": []string{"zach@hackclub.com"}, "subject": "html", "body": value,
			}), &res)
			plain, htmlPart := extractParts(t, fake.Sent()[0])
			if htmlPart == "" || plain == "" {
				t.Errorf("body=%q: plain=%q html=%q, want both HTML and derived text", value, plain, htmlPart)
			}
		}
	})

	t.Run("plain text with angle brackets", func(t *testing.T) {
		for _, value := range []string{
			"Hi <name@example.com>",
			"See <https://example.com/path?a=1>",
			"Plain text only",
		} {
			session, fake := connect(t)
			var res mailbox.SendResult
			structured(t, call(t, session, "send_email", map[string]any{
				"to": []string{"zach@hackclub.com"}, "subject": "text", "body": value,
			}), &res)
			plain, htmlPart := extractParts(t, fake.Sent()[0])
			if htmlPart != "" {
				t.Errorf("body=%q produced html part %q, want text only", value, htmlPart)
			}
			if strings.TrimSpace(plain) != value {
				t.Errorf("body=%q: plain=%q, want %q", value, plain, value)
			}
		}
	})
}

func TestBodyAliasConflictsRefused(t *testing.T) {
	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"html and html_body", map[string]any{"html": "<p>a</p>", "html_body": "<p>b</p>"}, "pass html or html_body, not both"},
		{"html and body_html", map[string]any{"html": "<p>a</p>", "body_html": "<p>b</p>"}, "pass html or body_html, not both"},
		{"html_body and body_html", map[string]any{"html_body": "<p>a</p>", "body_html": "<p>b</p>"}, "pass html_body or body_html, not both"},
		{"text and text_body", map[string]any{"text": "a", "text_body": "b"}, "pass text or text_body, not both"},
		{"text and body_text", map[string]any{"text": "a", "body_text": "b"}, "pass text or body_text, not both"},
		{"text_body and body_text", map[string]any{"text_body": "a", "body_text": "b"}, "pass text_body or body_text, not both"},
		{"html and body as html", map[string]any{"html": "<p>a</p>", "body": "<p>b</p>"}, "pass html or body, not both"},
		{"text and body as text", map[string]any{"text": "a", "body": "b"}, "pass text or body, not both"},
		{"html_body and body as html", map[string]any{"html_body": "<p>a</p>", "body": "<p>b</p>"}, "pass html_body or body, not both"},
		{"text_body and body as text", map[string]any{"text_body": "a", "body": "b"}, "pass text_body or body, not both"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			session, fake := connect(t)
			args := map[string]any{"to": []string{"zach@hackclub.com"}, "subject": "conflict"}
			for k, v := range tc.args {
				args[k] = v
			}
			res := call(t, session, "send_email", args)
			if !res.IsError || !strings.Contains(text(res), tc.want) {
				t.Fatalf("error=%v %q, want %q", res.IsError, text(res), tc.want)
			}
			if len(fake.Sent()) != 0 {
				t.Fatalf("conflicting call sent %d messages", len(fake.Sent()))
			}
		})
	}
}

func TestBodyAliasStyleChecked(t *testing.T) {
	for name, body := range map[string]string{
		"plain": "Done — shipped.",
		"html":  "<p>Done — shipped.</p>",
	} {
		t.Run(name, func(t *testing.T) {
			session, fake := styleSession(t)
			refused := call(t, session, "send_email", map[string]any{
				"to": []string{"zach@hackclub.com"}, "subject": "hi", "body": body,
			})
			if !refused.IsError || !strings.Contains(text(refused), "em dash") || len(fake.Sent()) != 0 {
				t.Fatalf("body=%q: error=%v %q, sent=%d", body, refused.IsError, text(refused), len(fake.Sent()))
			}
		})
	}
}

func TestBodyAliasDoesNotBypassGate(t *testing.T) {
	session, fake := connect(t)
	for _, field := range []string{"to", "cc", "bcc"} {
		args := map[string]any{
			"to":      []string{"zach@hackclub.com"},
			"subject": "hi",
			"body":    "<p>hello</p>",
		}
		args[field] = []string{"stranger@example.com"}
		blocked := call(t, session, "send_email", args)
		if !blocked.IsError || !strings.Contains(text(blocked), "not allowed") {
			t.Fatalf("%s: error=%v %q", field, blocked.IsError, text(blocked))
		}
	}
	if len(fake.Sent()) != 0 {
		t.Fatalf("delivered %d messages", len(fake.Sent()))
	}
	for _, req := range fake.Requests() {
		if strings.Contains(req, "/send") {
			t.Fatalf("blocked request reached Gmail send: %q", req)
		}
	}
}

func TestBodyAliasesAcrossAllSevenTools(t *testing.T) {
	session, fake := styleSession(t)
	inbound := fake.AddMessage("From: zach@hackclub.com\nTo: "+bot+"\nSubject: Q\nMessage-ID: <q1@x>\n\nQuestion?\n", "INBOX")

	// 1. send_email
	var sent mailbox.SendResult
	structured(t, call(t, session, "send_email", map[string]any{
		"to": []string{"zach@hackclub.com"}, "subject": "s", "body": "<p>Send body</p>",
	}), &sent)
	if _, htmlPart := extractParts(t, fake.Sent()[0]); !strings.Contains(htmlPart, "Send body") {
		t.Fatalf("send_email html = %q", htmlPart)
	}

	// 2. reply_to_message
	structured(t, call(t, session, "reply_to_message", map[string]any{
		"message_id": inbound, "html_body": "<p>Reply body</p>",
	}), &sent)
	if _, htmlPart := extractParts(t, fake.Sent()[1]); !strings.Contains(htmlPart, "Reply body") {
		t.Fatalf("reply_to_message html = %q", htmlPart)
	}

	// 3. forward_message
	structured(t, call(t, session, "forward_message", map[string]any{
		"message_id": inbound, "to": []string{"zach@hackclub.com"}, "text_body": "Forward note",
	}), &sent)
	if plain, _ := extractParts(t, fake.Sent()[2]); !strings.Contains(plain, "Forward note") {
		t.Fatalf("forward_message plain = %q", plain)
	}

	// 4. create_draft
	var draft mailbox.DraftSummary
	structured(t, call(t, session, "create_draft", map[string]any{
		"to": []string{"zach@hackclub.com"}, "subject": "d", "body_html": "<p>Draft html</p>",
	}), &draft)
	var gotDraft mailbox.Draft
	structured(t, call(t, session, "get_draft", map[string]any{"draft_id": draft.ID}), &gotDraft)
	if !strings.Contains(gotDraft.Message.HTML, "Draft html") {
		t.Fatalf("create_draft html = %q", gotDraft.Message.HTML)
	}

	// 5. update_draft
	structured(t, call(t, session, "update_draft", map[string]any{
		"draft_id": draft.ID, "to": []string{"zach@hackclub.com"}, "subject": "d2", "body_text": "Updated text",
	}), &draft)
	structured(t, call(t, session, "get_draft", map[string]any{"draft_id": draft.ID}), &gotDraft)
	if !strings.Contains(gotDraft.Message.Text, "Updated text") {
		t.Fatalf("update_draft text = %q", gotDraft.Message.Text)
	}

	// 6. create_reply_draft
	var replyDraft mailbox.DraftSummary
	structured(t, call(t, session, "create_reply_draft", map[string]any{
		"message_id": inbound, "body": "Reply draft text",
	}), &replyDraft)
	structured(t, call(t, session, "get_draft", map[string]any{"draft_id": replyDraft.ID}), &gotDraft)
	if !strings.Contains(gotDraft.Message.Text, "Reply draft text") {
		t.Fatalf("create_reply_draft text = %q", gotDraft.Message.Text)
	}

	// 7. check_style (with body, and draft_id + body conflict)
	var report mailbox.StyleReport
	structured(t, call(t, session, "check_style", map[string]any{
		"to": []string{"zach@hackclub.com"}, "body": "<p>Done — shipped.</p>",
	}), &report)
	if !report.WouldRefuse || len(report.Findings) != 1 || report.Findings[0].Rule != "em_dash" {
		t.Fatalf("check_style report = %#v", report)
	}
	if res := call(t, session, "check_style", map[string]any{"draft_id": draft.ID, "body": "x"}); !res.IsError {
		t.Fatalf("check_style draft_id+body should fail, got %#v", res)
	}
}
