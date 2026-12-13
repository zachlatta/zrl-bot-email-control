package mcpserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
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
