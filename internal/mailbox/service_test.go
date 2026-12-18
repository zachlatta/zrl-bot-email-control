package mailbox

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/zrl-bot-email-control/internal/gmailfake"
	"github.com/zachlatta/zrl-bot-email-control/internal/recipients"
	"google.golang.org/api/gmail/v1"
)

const bot = "zrl-bot@hackclub.com"

func newService(t *testing.T) (*Service, *gmailfake.Server) {
	t.Helper()
	fake := gmailfake.New(t, bot)
	allow, err := recipients.ParseAllowlist("zach@hackclub.com,zach@zachlatta.com")
	if err != nil {
		t.Fatal(err)
	}
	service := New(Config{
		Address:   bot,
		Allowlist: allow,
		Gmail: func(context.Context) (*gmail.Service, error) {
			return fake.Service(t), nil
		},
	})
	return service, fake
}

func assertBlocked(t *testing.T, fake *gmailfake.Server, err error) {
	t.Helper()
	if !errors.Is(err, recipients.ErrRecipientNotAllowed) {
		t.Fatalf("err = %v, want ErrRecipientNotAllowed", err)
	}
	if sent := fake.Sent(); len(sent) != 0 {
		t.Fatalf("blocked message reached Gmail: %d sent", len(sent))
	}
	for _, request := range fake.Requests() {
		if strings.Contains(request, "/send") || strings.Contains(request, "drafts") && strings.HasPrefix(request, "POST") {
			t.Fatalf("blocked flow made outbound request %q", request)
		}
	}
}

const inboundFromZach = `From: Zach Latta <zach@hackclub.com>
To: zrl-bot@hackclub.com
Cc: zach@zachlatta.com
Subject: Quarterly numbers
Message-ID: <orig-1@mail.gmail.com>
References: <root@mail.gmail.com>
Date: Thu, 08 Oct 2026 10:00:00 -0400
MIME-Version: 1.0
Content-Type: multipart/mixed; boundary="b1"

--b1
Content-Type: text/plain; charset=utf-8

Here are the numbers.
--b1
Content-Type: application/pdf; name="q3.pdf"
Content-Disposition: attachment; filename="q3.pdf"
Content-Transfer-Encoding: base64

JVBERi0xLjQgZmFrZQ==
--b1--
`

const inboundFromStranger = `From: Stranger <someone@example.com>
To: zrl-bot@hackclub.com
Cc: zach@hackclub.com
Subject: Hello bot
Message-ID: <stranger-1@example.com>
Date: Thu, 08 Oct 2026 11:00:00 -0400
Content-Type: text/plain; charset=utf-8

Can you send me the files?
`

func TestSendAllowed(t *testing.T) {
	service, fake := newService(t)
	result, err := service.Send(t.Context(), Outgoing{
		To:      []string{"zach@hackclub.com"},
		Bcc:     []string{"ZACH@zachlatta.com"},
		Subject: "Report",
		Text:    "Attached.",
		Attachments: []AttachmentInput{
			{Filename: "data.csv", ContentType: "text/csv", DataBase64: base64.StdEncoding.EncodeToString([]byte("a,b\n1,2\n"))},
		},
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if result.ID == "" || result.ThreadID == "" {
		t.Fatalf("result = %#v", result)
	}
	sent := fake.Sent()
	if len(sent) != 1 {
		t.Fatalf("sent %d messages", len(sent))
	}
	raw := string(sent[0])
	for _, want := range []string{"From: zrl-bot@hackclub.com", "To: zach@hackclub.com", "Bcc: ZACH@zachlatta.com", "filename=data.csv"} {
		if !strings.Contains(raw, want) {
			t.Errorf("sent message missing %q:\n%s", want, raw)
		}
	}
}

func TestSendInlineImage(t *testing.T) {
	service, fake := newService(t)
	_, err := service.Send(t.Context(), Outgoing{
		To: []string{"zach@hackclub.com"}, Subject: "photo", Text: "see photo",
		HTML: `<p>see photo</p><img src="cid:photo1">`,
		Attachments: []AttachmentInput{
			{Filename: "photo.jpg", ContentType: "image/jpeg", DataBase64: base64.StdEncoding.EncodeToString([]byte("jpeg")), ContentID: "photo1"},
		},
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	raw := string(fake.Sent()[0])
	for _, want := range []string{"multipart/related", "Content-Id: <photo1>", "Content-Disposition: inline"} {
		if !strings.Contains(raw, want) {
			t.Errorf("sent message missing %q:\n%s", want, raw)
		}
	}
}

func TestSendInlineImageStillGated(t *testing.T) {
	service, fake := newService(t)
	_, err := service.Send(t.Context(), Outgoing{
		To: []string{"zach@hackclub.com"}, Bcc: []string{"someone@example.com"}, Text: "x", HTML: `<img src="cid:a">`,
		Attachments: []AttachmentInput{{Filename: "a.png", DataBase64: base64.StdEncoding.EncodeToString([]byte("png")), ContentID: "a"}},
	})
	assertBlocked(t, fake, err)
}

// reply_to sets Reply-To, so a note the bot files in its own inbox (To: the
// bot) is answered at Zach's address. Reply-To must be allowlisted too.
func TestSendWithReplyTo(t *testing.T) {
	service, fake := newService(t)
	_, err := service.Send(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, ReplyTo: []string{"zach@zachlatta.com"}, Subject: "Task", Text: "Started."})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if raw := string(fake.Sent()[0]); !strings.Contains(raw, "Reply-To: zach@zachlatta.com") {
		t.Errorf("sent message missing Reply-To:\n%s", raw)
	}
}

func TestSendReplyToStrangerBlocked(t *testing.T) {
	for _, replyTo := range []string{"someone@example.com", "Zach <zach@hackclub.com>"} {
		service, fake := newService(t)
		_, err := service.Send(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, ReplyTo: []string{replyTo}, Text: "hi"})
		assertBlocked(t, fake, err)
	}
}

func TestSendBlockedAnywhere(t *testing.T) {
	for name, outgoing := range map[string]Outgoing{
		"to":           {To: []string{"someone@example.com"}},
		"cc":           {To: []string{"zach@hackclub.com"}, Cc: []string{"someone@example.com"}},
		"bcc":          {To: []string{"zach@hackclub.com"}, Bcc: []string{"someone@example.com"}},
		"no recipient": {Subject: "x"},
		"plus address": {To: []string{"zach+x@hackclub.com"}},
	} {
		t.Run(name, func(t *testing.T) {
			service, fake := newService(t)
			outgoing.Text = "hi"
			_, err := service.Send(t.Context(), outgoing)
			assertBlocked(t, fake, err)
		})
	}
}

func TestSendRejectsDisplayNameInjection(t *testing.T) {
	service, fake := newService(t)
	_, err := service.Send(t.Context(), Outgoing{To: []string{"zach@hackclub.com, someone@example.com"}, Text: "hi"})
	if err == nil {
		t.Fatal("Send accepted a comma-joined address list")
	}
	if len(fake.Sent()) != 0 {
		t.Fatal("message reached Gmail")
	}
	_, err = service.Send(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Subject: "x\r\nBcc: someone@example.com", Text: "hi"})
	if err == nil || len(fake.Sent()) != 0 {
		t.Fatalf("header injection via subject: err=%v sent=%d", err, len(fake.Sent()))
	}
}

func TestReplyToAllowedSender(t *testing.T) {
	service, fake := newService(t)
	id := fake.AddMessage(inboundFromZach, "INBOX", "UNREAD")
	original, _ := fake.Message(id)
	result, err := service.Reply(t.Context(), ReplyInput{MessageID: id, Text: "Thanks!"})
	if err != nil {
		t.Fatalf("Reply: %v", err)
	}
	if result.ThreadID != original.ThreadID {
		t.Errorf("reply thread = %q, want %q", result.ThreadID, original.ThreadID)
	}
	raw := string(fake.Sent()[0])
	for _, want := range []string{"To: zach@hackclub.com", "Subject: Re: Quarterly numbers", "In-Reply-To: <orig-1@mail.gmail.com>", "References: <root@mail.gmail.com> <orig-1@mail.gmail.com>", "Thanks!", "> Here are the numbers."} {
		if !strings.Contains(raw, want) {
			t.Errorf("reply missing %q:\n%s", want, raw)
		}
	}
	if strings.Contains(raw, "Cc:") {
		t.Errorf("plain reply should not cc anyone:\n%s", raw)
	}
}

func TestReplyQuotesOriginalInHTML(t *testing.T) {
	service, fake := newService(t)
	id := fake.AddMessage(inboundFromZach, "INBOX")
	if _, err := service.Reply(t.Context(), ReplyInput{MessageID: id, Text: "Done.\n\nSecond <line>."}); err != nil {
		t.Fatalf("Reply: %v", err)
	}
	decoded, err := io.ReadAll(quotedprintable.NewReader(strings.NewReader(string(fake.Sent()[0]))))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	raw := string(decoded)
	for _, want := range []string{
		"text/html",
		"<div>Done.</div><div><br></div><div>Second &lt;line&gt;.</div>",
		`<div class="gmail_quote">`,
		`<blockquote class="gmail_quote"`,
		"<div>Here are the numbers.</div></blockquote>",
		"On Thu, Oct 8, 2026 at 10:00 AM Zach Latta &lt;zach@hackclub.com&gt; wrote:",
		"On Thu, Oct 8, 2026 at 10:00 AM Zach Latta <zach@hackclub.com> wrote:\r\n> Here are the numbers.",
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("reply missing %q:\n%s", want, raw)
		}
	}
}

func TestReplyAllToAllowedParticipants(t *testing.T) {
	service, fake := newService(t)
	id := fake.AddMessage(inboundFromZach, "INBOX")
	if _, err := service.Reply(t.Context(), ReplyInput{MessageID: id, ReplyAll: true, Text: "ok"}); err != nil {
		t.Fatalf("Reply all: %v", err)
	}
	raw := string(fake.Sent()[0])
	if !strings.Contains(raw, "Cc: zach@zachlatta.com") || strings.Contains(raw, "zrl-bot@hackclub.com\r\nCc") {
		t.Errorf("reply-all recipients wrong:\n%s", raw)
	}
	if strings.Contains(strings.SplitN(raw, "\r\n\r\n", 2)[0], "To: zrl-bot") || strings.Contains(raw, "Cc: zrl-bot") {
		t.Errorf("reply-all included the bot itself:\n%s", raw)
	}
}

func TestReplyToStrangerBlocked(t *testing.T) {
	service, fake := newService(t)
	id := fake.AddMessage(inboundFromStranger, "INBOX")
	_, err := service.Reply(t.Context(), ReplyInput{MessageID: id, Text: "sure"})
	assertBlocked(t, fake, err)
	_, err = service.Reply(t.Context(), ReplyInput{MessageID: id, ReplyAll: true, Text: "sure"})
	assertBlocked(t, fake, err)
}

// A reply to the bot's own message (such as a voice-memo task email that
// starts a thread) goes to that message's recipients, not back to the bot.
func TestReplyToOwnMessageGoesToItsRecipients(t *testing.T) {
	service, fake := newService(t)
	id := fake.AddMessage("From: zrl-bot@hackclub.com\nTo: zach@zachlatta.com\nSubject: Voice memo task: call the vet\nMessage-ID: <own-1@zrl-bot-email-control>\n\nOn it.\n", "SENT")
	result, err := service.Reply(t.Context(), ReplyInput{MessageID: id, Text: "Booked for Monday.", OmitQuote: true})
	if err != nil {
		t.Fatalf("Reply: %v", err)
	}
	if !slices.Equal(result.To, []string{"zach@zachlatta.com"}) {
		t.Errorf("reply to = %v, want [zach@zachlatta.com]", result.To)
	}
}

// A note the bot sent to itself with Reply-To (a voice-memo task email filed
// quietly in its own inbox) is answered at the Reply-To address.
func TestReplyToOwnMessageUsesReplyTo(t *testing.T) {
	service, fake := newService(t)
	id := fake.AddMessage("From: zrl-bot@hackclub.com\nTo: zrl-bot@hackclub.com\nReply-To: zach@zachlatta.com\nSubject: Voice memo task: call the vet\nMessage-ID: <own-3@zrl-bot-email-control>\n\nOn it.\n", "SENT", "INBOX")
	result, err := service.Reply(t.Context(), ReplyInput{MessageID: id, Text: "Booked for Monday.", OmitQuote: true})
	if err != nil {
		t.Fatalf("Reply: %v", err)
	}
	if !slices.Equal(result.To, []string{"zach@zachlatta.com"}) {
		t.Errorf("reply to = %v, want [zach@zachlatta.com]", result.To)
	}
}

func TestReplyToOwnMessageToStrangerBlocked(t *testing.T) {
	service, fake := newService(t)
	for _, header := range []string{"To: someone@example.com", "To: zach@hackclub.com\nCc: someone@example.com", "To: zach@hackclub.com\nBcc: someone@example.com"} {
		id := fake.AddMessage("From: zrl-bot@hackclub.com\n"+header+"\nSubject: Old note\nMessage-ID: <own-2@zrl-bot-email-control>\n\nHi.\n", "SENT")
		if header == "To: someone@example.com" {
			_, err := service.Reply(t.Context(), ReplyInput{MessageID: id, Text: "again"})
			assertBlocked(t, fake, err)
		}
		_, err := service.Reply(t.Context(), ReplyInput{MessageID: id, ReplyAll: true, Text: "again"})
		if strings.Contains(header, "Bcc") {
			// Bcc is never carried into a reply; the reply goes to To only.
			if err != nil {
				t.Fatalf("reply-all to own message with Bcc: %v", err)
			}
			if raw := string(fake.Sent()[len(fake.Sent())-1]); strings.Contains(raw, "someone@example.com") {
				t.Fatalf("Bcc recipient leaked into reply:\n%s", raw)
			}
			continue
		}
		assertBlocked(t, fake, err)
	}
}

func TestReplyWithExplicitRecipientsOverride(t *testing.T) {
	service, fake := newService(t)
	id := fake.AddMessage(inboundFromStranger, "INBOX")
	if _, err := service.Reply(t.Context(), ReplyInput{MessageID: id, To: []string{"zach@hackclub.com"}, Text: "FYI"}); err != nil {
		t.Fatalf("Reply override: %v", err)
	}
	if raw := string(fake.Sent()[0]); !strings.Contains(raw, "To: zach@hackclub.com") || strings.Contains(raw, "someone@example.com\r\n") && strings.Contains(raw, "To: someone") {
		t.Errorf("override reply raw:\n%s", raw)
	}
}

func TestForwardIncludesAttachments(t *testing.T) {
	service, fake := newService(t)
	id := fake.AddMessage(inboundFromStranger, "INBOX")
	withAttachment := fake.AddMessage(inboundFromZach, "INBOX")
	if _, err := service.Forward(t.Context(), ForwardInput{MessageID: withAttachment, To: []string{"zach@zachlatta.com"}, Text: "see below"}); err != nil {
		t.Fatalf("Forward: %v", err)
	}
	raw := string(fake.Sent()[0])
	for _, want := range []string{"Subject: Fwd: Quarterly numbers", "see below", "---------- Forwarded message ---------", "filename=q3.pdf", "JVBERi0xLjQgZmFrZQ=="} {
		if !strings.Contains(raw, want) {
			t.Errorf("forward missing %q:\n%s", want, raw)
		}
	}
	_, err := service.Forward(t.Context(), ForwardInput{MessageID: id, To: []string{"zach@hackclub.com"}, Bcc: []string{"someone@example.com"}})
	if !errors.Is(err, recipients.ErrRecipientNotAllowed) || len(fake.Sent()) != 1 {
		t.Fatalf("forward to stranger: err=%v sent=%d", err, len(fake.Sent()))
	}
}

func TestSendWithAttachmentFromExistingMessage(t *testing.T) {
	service, fake := newService(t)
	id := fake.AddMessage(inboundFromZach, "INBOX")
	detail, err := service.GetMessage(t.Context(), id, GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.Attachments) != 1 {
		t.Fatalf("attachments = %#v", detail.Attachments)
	}
	_, err = service.Send(t.Context(), Outgoing{
		To: []string{"zach@hackclub.com"}, Subject: "again", Text: "here",
		Attachments: []AttachmentInput{{FromMessageID: id, AttachmentID: detail.Attachments[0].AttachmentID}},
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if raw := string(fake.Sent()[0]); !strings.Contains(raw, "filename=q3.pdf") || !strings.Contains(raw, "JVBERi0xLjQgZmFrZQ==") {
		t.Errorf("re-attached file missing:\n%s", raw)
	}
}

func TestReadSearchAndAttachments(t *testing.T) {
	service, fake := newService(t)
	fake.AddMessage(inboundFromStranger, "INBOX")
	id := fake.AddMessage(inboundFromZach, "INBOX", "UNREAD")
	result, err := service.Search(t.Context(), SearchInput{Query: "quarterly"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(result.Messages) != 1 || result.Messages[0].ID != id || result.Messages[0].Subject != "Quarterly numbers" || !strings.Contains(result.Messages[0].From, "zach@hackclub.com") {
		t.Fatalf("Search = %#v", result.Messages)
	}
	if !slices.Contains(result.Messages[0].LabelIDs, "UNREAD") {
		t.Errorf("labels = %v", result.Messages[0].LabelIDs)
	}
	detail, err := service.GetMessage(t.Context(), id, GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(detail.Text) != "Here are the numbers." || detail.Cc != "zach@zachlatta.com" {
		t.Fatalf("detail = %#v", detail)
	}
	attachment, err := service.GetAttachment(t.Context(), AttachmentRequest{MessageID: id, AttachmentID: detail.Attachments[0].AttachmentID})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := base64.StdEncoding.DecodeString(attachment.DataBase64)
	if string(data) != "%PDF-1.4 fake" || attachment.Filename != "q3.pdf" || attachment.MimeType != "application/pdf" {
		t.Fatalf("attachment = %#v (%q)", attachment, data)
	}
	if _, err := service.GetAttachment(t.Context(), AttachmentRequest{MessageID: id, AttachmentID: detail.Attachments[0].AttachmentID, MaxBytes: 3}); err == nil {
		t.Fatal("GetAttachment ignored max_bytes")
	}
	thread, err := service.GetThread(t.Context(), detail.ThreadID, ThreadOptions{})
	if err != nil || len(thread.Messages) != 1 {
		t.Fatalf("GetThread = %#v, %v", thread, err)
	}
	threads, err := service.SearchThreads(t.Context(), SearchInput{Query: "hello bot"})
	if err != nil || len(threads.Threads) != 1 || threads.Threads[0].Subject != "Hello bot" {
		t.Fatalf("SearchThreads = %#v, %v", threads, err)
	}
}

func TestOrganize(t *testing.T) {
	service, fake := newService(t)
	id := fake.AddMessage(inboundFromZach, "INBOX", "UNREAD")
	ctx := t.Context()

	label, err := service.CreateLabel(ctx, LabelInput{Name: "Finance/Reports"})
	if err != nil {
		t.Fatalf("CreateLabel: %v", err)
	}
	if err := service.ModifyMessages(ctx, []string{id}, []string{"finance/reports", "STARRED"}, []string{"UNREAD"}); err != nil {
		t.Fatalf("ModifyMessages: %v", err)
	}
	message, _ := fake.Message(id)
	if !slices.Contains(message.LabelIDs, label.ID) || !slices.Contains(message.LabelIDs, "STARRED") || slices.Contains(message.LabelIDs, "UNREAD") {
		t.Fatalf("labels after modify = %v", message.LabelIDs)
	}
	if err := service.ModifyMessages(ctx, []string{id}, []string{"No Such Label"}, nil); err == nil {
		t.Fatal("unknown label name accepted")
	}
	if err := service.Archive(ctx, []string{id}); err != nil {
		t.Fatal(err)
	}
	message, _ = fake.Message(id)
	if slices.Contains(message.LabelIDs, "INBOX") {
		t.Fatal("archive left INBOX")
	}
	if _, err := service.UpdateLabel(ctx, label.ID, LabelInput{Name: "Finance/Q3"}); err != nil {
		t.Fatal(err)
	}
	labels, _ := service.ListLabels(ctx)
	if !slices.ContainsFunc(labels, func(l Label) bool { return l.Name == "Finance/Q3" }) {
		t.Fatalf("labels = %#v", labels)
	}
	if err := service.Trash(ctx, []string{id}); err != nil {
		t.Fatal(err)
	}
	message, _ = fake.Message(id)
	if !slices.Contains(message.LabelIDs, "TRASH") {
		t.Fatal("trash did not apply")
	}
	if err := service.Untrash(ctx, []string{id}); err != nil {
		t.Fatal(err)
	}
	if err := service.ModifyThread(ctx, message.ThreadID, []string{"INBOX"}, nil); err != nil {
		t.Fatal(err)
	}
	message, _ = fake.Message(id)
	if !slices.Contains(message.LabelIDs, "INBOX") || slices.Contains(message.LabelIDs, "TRASH") {
		t.Fatalf("after untrash+thread modify: %v", message.LabelIDs)
	}
	if err := service.DeleteLabel(ctx, label.ID); err != nil {
		t.Fatal(err)
	}
	if err := service.DeletePermanently(ctx, []string{id}); err != nil {
		t.Fatal(err)
	}
	if _, ok := fake.Message(id); ok {
		t.Fatal("message survived permanent delete")
	}
}

func TestDraftsAreGatedAndSendThroughTheGate(t *testing.T) {
	service, fake := newService(t)
	ctx := t.Context()

	_, err := service.CreateDraft(ctx, Outgoing{To: []string{"someone@example.com"}, Text: "x"})
	assertBlocked(t, fake, err)

	draft, err := service.CreateDraft(ctx, Outgoing{To: []string{"zach@hackclub.com"}, Subject: "draft", Text: "v1"})
	if err != nil {
		t.Fatalf("CreateDraft: %v", err)
	}
	if _, err := service.UpdateDraft(ctx, draft.ID, Outgoing{To: []string{"zach@hackclub.com"}, Cc: []string{"someone@example.com"}, Text: "v2"}); !errors.Is(err, recipients.ErrRecipientNotAllowed) {
		t.Fatalf("UpdateDraft to stranger: %v", err)
	}
	if _, err := service.UpdateDraft(ctx, draft.ID, Outgoing{To: []string{"zach@hackclub.com"}, Subject: "draft", Text: "v2"}); err != nil {
		t.Fatalf("UpdateDraft: %v", err)
	}
	drafts, err := service.ListDrafts(ctx, 10)
	if err != nil || len(drafts) != 1 || drafts[0].Subject != "draft" {
		t.Fatalf("ListDrafts = %#v, %v", drafts, err)
	}
	got, err := service.GetDraft(ctx, draft.ID)
	if err != nil || !strings.Contains(got.Message.Text, "v2") {
		t.Fatalf("GetDraft = %#v, %v", got, err)
	}

	// Someone edits the draft in the Gmail UI to add an outside recipient.
	fake.SetDraftRaw(draft.ID, "To: zach@hackclub.com\nBcc: someone@example.com\nSubject: sneaky\n\nbody\n")
	_, err = service.SendDraft(ctx, draft.ID, "")
	if !errors.Is(err, recipients.ErrRecipientNotAllowed) || len(fake.Sent()) != 0 {
		t.Fatalf("edited draft to stranger: err=%v sent=%d", err, len(fake.Sent()))
	}
	if len(fake.DraftIDs()) != 1 {
		t.Fatal("blocked draft should be left in place")
	}

	fake.SetDraftRaw(draft.ID, "To: zach@hackclub.com\nSubject: fine\n\nbody\n")
	sent, err := service.SendDraft(ctx, draft.ID, "")
	if err != nil {
		t.Fatalf("SendDraft: %v", err)
	}
	if len(fake.Sent()) != 1 || sent.ID == "" {
		t.Fatalf("SendDraft sent %d", len(fake.Sent()))
	}
	if ids := fake.DraftIDs(); len(ids) != 0 {
		t.Fatalf("draft not removed after send: %v", ids)
	}

	other, _ := service.CreateDraft(ctx, Outgoing{To: []string{"zach@hackclub.com"}, Text: "x"})
	if err := service.DeleteDraft(ctx, other.ID); err != nil {
		t.Fatal(err)
	}
}

func TestFiltersGateForwarding(t *testing.T) {
	service, fake := newService(t)
	ctx := t.Context()
	_, err := service.CreateFilter(ctx, FilterInput{From: "news@example.com", Forward: "someone@example.com"})
	if !errors.Is(err, recipients.ErrRecipientNotAllowed) || len(fake.Filters()) != 0 {
		t.Fatalf("forwarding filter to stranger: %v (%d filters)", err, len(fake.Filters()))
	}
	filter, err := service.CreateFilter(ctx, FilterInput{From: "news@example.com", AddLabels: []string{"STARRED"}, RemoveLabels: []string{"INBOX"}})
	if err != nil {
		t.Fatalf("CreateFilter: %v", err)
	}
	filters, err := service.ListFilters(ctx)
	if err != nil || len(filters) != 1 || filters[0].Criteria.From != "news@example.com" {
		t.Fatalf("ListFilters = %#v, %v", filters, err)
	}
	if err := service.DeleteFilter(ctx, filter.ID); err != nil {
		t.Fatal(err)
	}
}

func TestProfile(t *testing.T) {
	service, _ := newService(t)
	profile, err := service.Profile(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if profile.EmailAddress != bot || strings.Join(profile.AllowedRecipients, ",") != "zach@hackclub.com,zach@zachlatta.com" {
		t.Fatalf("Profile = %#v", profile)
	}
}

func TestWrongMailboxIsRefused(t *testing.T) {
	fake := gmailfake.New(t, "zach@hackclub.com")
	allow, _ := recipients.ParseAllowlist("zach@hackclub.com")
	service := New(Config{Address: bot, Allowlist: allow, Gmail: func(context.Context) (*gmail.Service, error) { return fake.Service(t), nil }})
	if _, err := service.Send(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Text: "x"}); err == nil || len(fake.Sent()) != 0 {
		t.Fatalf("sent from the wrong mailbox: %v", err)
	}
}

func TestAllowlistCheckedBeforeGmailIsContacted(t *testing.T) {
	allow, _ := recipients.ParseAllowlist("zach@hackclub.com")
	calls := 0
	service := New(Config{Address: bot, Allowlist: allow, Gmail: func(context.Context) (*gmail.Service, error) {
		calls++
		return nil, ErrNotConnected
	}})
	ctx := t.Context()
	stranger := Outgoing{To: []string{"zach@hackclub.com"}, Bcc: []string{"someone@example.com"}, Text: "x"}
	if _, err := service.Send(ctx, stranger); !errors.Is(err, recipients.ErrRecipientNotAllowed) {
		t.Errorf("Send = %v", err)
	}
	if _, err := service.CreateDraft(ctx, stranger); !errors.Is(err, recipients.ErrRecipientNotAllowed) {
		t.Errorf("CreateDraft = %v", err)
	}
	if _, err := service.Forward(ctx, ForwardInput{MessageID: "m", To: []string{"someone@example.com"}}); !errors.Is(err, recipients.ErrRecipientNotAllowed) {
		t.Errorf("Forward = %v", err)
	}
	if _, err := service.CreateFilter(ctx, FilterInput{Forward: "someone@example.com"}); !errors.Is(err, recipients.ErrRecipientNotAllowed) {
		t.Errorf("CreateFilter = %v", err)
	}
	if calls != 0 {
		t.Errorf("Gmail was contacted %d times for blocked requests", calls)
	}
}

func TestAttachmentIDsAreStableAcrossFetches(t *testing.T) {
	service, fake := newService(t)
	id := fake.AddMessage(inboundFromZach, "INBOX")
	first, _ := service.GetMessage(t.Context(), id, GetOptions{})
	second, _ := service.GetMessage(t.Context(), id, GetOptions{})
	if first.Attachments[0].AttachmentID != second.Attachments[0].AttachmentID {
		t.Fatalf("attachment IDs differ across fetches: %q vs %q", first.Attachments[0].AttachmentID, second.Attachments[0].AttachmentID)
	}
	// A raw Gmail ID from an earlier fetch still downloads.
	message := fake.Service(t)
	raw, _ := message.Users.Messages.Get("me", id).Do()
	var gmailID string
	walkParts(raw.Payload, func(p *gmail.MessagePart) {
		if p.Filename != "" {
			gmailID = p.Body.AttachmentId
		}
	})
	data, err := service.GetAttachment(t.Context(), AttachmentRequest{MessageID: id, AttachmentID: gmailID})
	if err != nil || data.Size != int64(len("%PDF-1.4 fake")) {
		t.Fatalf("raw-ID download = %#v, %v", data, err)
	}
}

const zachFollowUp = `From: Zach Latta <zach@hackclub.com>
To: zrl-bot@hackclub.com
Subject: Re: Quarterly numbers
Message-ID: <orig-2@mail.gmail.com>
In-Reply-To: <orig-1@mail.gmail.com>
References: <root@mail.gmail.com> <orig-1@mail.gmail.com>
Date: Thu, 08 Oct 2026 12:00:00 -0400
Content-Type: text/plain; charset=utf-8

Any update?

On Thu, Oct 8, 2026 at 10:00 AM Zach Latta <zach@hackclub.com>
wrote:
> Here are the numbers.
>
> Thanks
`

func TestSendIntoThreadRepliesToLatestMessage(t *testing.T) {
	service, fake := newService(t)
	first := fake.AddMessage(inboundFromZach, "INBOX")
	original, _ := fake.Message(first)
	fake.AddMessageInThread(original.ThreadID, zachFollowUp, "INBOX")

	result, err := service.Send(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Text: "Update: done.", ThreadID: original.ThreadID})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if result.ThreadID != original.ThreadID {
		t.Errorf("thread = %q, want %q", result.ThreadID, original.ThreadID)
	}
	raw := string(fake.Sent()[0])
	for _, want := range []string{"Subject: Re: Quarterly numbers\r\n", "In-Reply-To: <orig-2@mail.gmail.com>", "References: <root@mail.gmail.com> <orig-1@mail.gmail.com> <orig-2@mail.gmail.com>"} {
		if !strings.Contains(raw, want) {
			t.Errorf("threaded send missing %q:\n%s", want, raw)
		}
	}

	if _, err := service.Send(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Subject: "New subject", Text: "x", ThreadID: original.ThreadID}); err != nil {
		t.Fatal(err)
	}
	// The first update is now the thread's latest message, so the second
	// replies to it.
	firstUpdateID := strings.SplitN(strings.SplitN(raw, "Message-ID: ", 2)[1], "\r\n", 2)[0]
	if raw := string(fake.Sent()[1]); !strings.Contains(raw, "Subject: New subject\r\n") || !strings.Contains(raw, "In-Reply-To: "+firstUpdateID) || !strings.Contains(raw, "<orig-2@mail.gmail.com> "+firstUpdateID) {
		t.Errorf("explicit subject not kept or not threaded after %s:\n%s", firstUpdateID, raw)
	}

	for name, outgoing := range map[string]Outgoing{
		"to":  {To: []string{"someone@example.com"}},
		"cc":  {To: []string{"zach@hackclub.com"}, Cc: []string{"someone@example.com"}},
		"bcc": {To: []string{"zach@hackclub.com"}, Bcc: []string{"someone@example.com"}},
	} {
		t.Run(name, func(t *testing.T) {
			service, fake := newService(t)
			id := fake.AddMessage(inboundFromZach, "INBOX")
			message, _ := fake.Message(id)
			outgoing.ThreadID, outgoing.Text = message.ThreadID, "hi"
			_, err := service.Send(t.Context(), outgoing)
			assertBlocked(t, fake, err)
		})
	}
}

func TestGetThreadTrimsQuotedHistory(t *testing.T) {
	service, fake := newService(t)
	first := fake.AddMessage(inboundFromZach, "INBOX")
	original, _ := fake.Message(first)
	fake.AddMessageInThread(original.ThreadID, zachFollowUp, "INBOX")

	thread, err := service.GetThread(t.Context(), original.ThreadID, ThreadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(thread.Messages[1].Text); got != "Any update?" || !thread.Messages[1].QuotedTrimmed {
		t.Errorf("follow-up text = %q (trimmed=%v), want only the new text", got, thread.Messages[1].QuotedTrimmed)
	}
	if got := strings.TrimSpace(thread.Messages[0].Text); got != "Here are the numbers." || thread.Messages[0].QuotedTrimmed {
		t.Errorf("first message changed: %q", got)
	}

	full, err := service.GetThread(t.Context(), original.ThreadID, ThreadOptions{IncludeQuoted: true})
	if err != nil {
		t.Fatal(err)
	}
	if text := full.Messages[1].Text; !strings.Contains(text, "> Here are the numbers.") || full.Messages[1].QuotedTrimmed {
		t.Errorf("include_quoted dropped the quote: %q", text)
	}
}

func TestTrimQuotedKeepsInlineReplies(t *testing.T) {
	for name, text := range map[string]string{
		"inline answers": "> question one\nanswer one\n> question two\nanswer two\n",
		"no quote":       "Just text.\n",
		"only a quote":   "> all quoted\n",
	} {
		got, trimmed := trimQuoted(text)
		if trimmed || got != text {
			t.Errorf("%s: trimQuoted changed %q to %q", name, text, got)
		}
	}
	got, trimmed := trimQuoted("Sounds good.\n\nOn Fri, Oct 9, 2026 at 9:00 AM Bot <zrl-bot@hackclub.com> wrote:\n\n> earlier\n> more\n\n")
	if !trimmed || got != "Sounds good." {
		t.Errorf("trimQuoted = %q, %v", got, trimmed)
	}
}

func TestGetAttachmentInChunks(t *testing.T) {
	service, fake := newService(t)
	id := fake.AddMessage(inboundFromZach, "INBOX")
	detail, _ := service.GetMessage(t.Context(), id, GetOptions{})
	attachmentID := detail.Attachments[0].AttachmentID
	const whole = "%PDF-1.4 fake"

	var got []byte
	offset := int64(0)
	for range 10 {
		chunk, err := service.GetAttachment(t.Context(), AttachmentRequest{MessageID: id, AttachmentID: attachmentID, Offset: offset, Length: 5})
		if err != nil {
			t.Fatalf("chunk at %d: %v", offset, err)
		}
		data, _ := base64.StdEncoding.DecodeString(chunk.DataBase64)
		if chunk.Size != int64(len(whole)) || chunk.Offset != offset || chunk.Length != int64(len(data)) {
			t.Fatalf("chunk metadata = %+v", chunk)
		}
		got = append(got, data...)
		if chunk.NextOffset == 0 {
			break
		}
		offset = chunk.NextOffset
	}
	if string(got) != whole {
		t.Fatalf("reassembled %q, want %q", got, whole)
	}
	if _, err := service.GetAttachment(t.Context(), AttachmentRequest{MessageID: id, AttachmentID: attachmentID, Offset: 100}); err == nil {
		t.Fatal("offset past the end was accepted")
	}
	_, err := service.GetAttachment(t.Context(), AttachmentRequest{MessageID: id, AttachmentID: attachmentID, MaxBytes: 3})
	if err == nil || !strings.Contains(err.Error(), "offset") {
		t.Fatalf("oversized download error should point to offset/length: %v", err)
	}
}

func TestSearchKeepsGmailOrder(t *testing.T) {
	service, fake := newService(t)
	var ids []string
	for i := range 12 {
		ids = append(ids, fake.AddMessage(strings.Replace(inboundFromStranger, "Hello bot", fmt.Sprintf("Hello bot %d", i), 1), "INBOX"))
	}
	result, err := service.Search(t.Context(), SearchInput{Query: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, message := range result.Messages {
		got = append(got, message.ID)
	}
	want := slices.Clone(ids)
	slices.Reverse(want) // the fake lists newest first, like Gmail
	if !slices.Equal(got, want) {
		t.Fatalf("search order = %v, want Gmail order %v", got, want)
	}
}

func TestForwardEmbedsOnlyTheOriginalBody(t *testing.T) {
	service, fake := newService(t)
	id := fake.AddMessage("From: zach@hackclub.com\nTo: zrl-bot@hackclub.com\nSubject: Receipt\nContent-Type: text/html; charset=utf-8\n\n<html><head><title>t</title></head><body><p>Total $5</p></body></html>\n", "INBOX")
	if _, err := service.Forward(t.Context(), ForwardInput{MessageID: id, To: []string{"zach@hackclub.com"}, Text: "fyi"}); err != nil {
		t.Fatal(err)
	}
	decoded, _ := io.ReadAll(quotedprintable.NewReader(strings.NewReader(string(fake.Sent()[0]))))
	raw := string(decoded)
	if !strings.Contains(raw, "<p>Total $5</p>") || strings.Contains(raw, "<html>") || strings.Contains(raw, "<head>") {
		t.Fatalf("forward should embed only the original body:\n%s", raw)
	}
}

// Gmail keeps each sender's Date header offset, so a thread mixes -0400,
// +0000 and -0700 and its raw dates read out of order. Every date the server
// returns is the same instant in one zone.
func TestDatesAreInOneZone(t *testing.T) {
	service, fake := newService(t)
	first := fake.AddMessage(strings.Replace(inboundFromZach, "Thu, 08 Oct 2026 10:00:00 -0400", "Thu, 08 Oct 2026 14:00:00 +0000", 1), "INBOX")
	original, _ := fake.Message(first)
	fake.AddMessageInThread(original.ThreadID, strings.Replace(zachFollowUp, "Thu, 08 Oct 2026 12:00:00 -0400", "Thu, 08 Oct 2026 09:00:00 -0700", 1), "INBOX")

	thread, err := service.GetThread(t.Context(), original.ThreadID, ThreadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := []string{thread.Messages[0].Date, thread.Messages[1].Date}; !slices.Equal(got, []string{"Thu, 08 Oct 2026 10:00:00 -0400", "Thu, 08 Oct 2026 12:00:00 -0400"}) {
		t.Errorf("thread dates = %v", got)
	}
	search, err := service.Search(t.Context(), SearchInput{})
	if err != nil || search.Messages[1].Date != "Thu, 08 Oct 2026 10:00:00 -0400" {
		t.Errorf("search date = %#v, %v", search.Messages, err)
	}
	threads, err := service.SearchThreads(t.Context(), SearchInput{})
	if err != nil || threads.Threads[0].LastDate != "Thu, 08 Oct 2026 12:00:00 -0400" {
		t.Errorf("thread last_date = %#v, %v", threads.Threads, err)
	}
}

// Agents check who a reply went to; the send result says so directly.
func TestSendResultsListRecipients(t *testing.T) {
	service, fake := newService(t)
	id := fake.AddMessage(inboundFromZach, "INBOX")

	sent, err := service.Send(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Bcc: []string{"zach@zachlatta.com"}, Subject: "Report", Text: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sent.To, []string{"zach@hackclub.com"}) || sent.Cc != nil || !slices.Equal(sent.Bcc, []string{"zach@zachlatta.com"}) || sent.Subject != "Report" {
		t.Errorf("send result = %#v", sent)
	}
	reply, err := service.Reply(t.Context(), ReplyInput{MessageID: id, ReplyAll: true, Text: "ok"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(reply.To, []string{"zach@hackclub.com"}) || !slices.Equal(reply.Cc, []string{"zach@zachlatta.com"}) || reply.Subject != "Re: Quarterly numbers" {
		t.Errorf("reply result = %#v", reply)
	}
	forward, err := service.Forward(t.Context(), ForwardInput{MessageID: id, To: []string{"zach@zachlatta.com"}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(forward.To, []string{"zach@zachlatta.com"}) || forward.Subject != "Fwd: Quarterly numbers" {
		t.Errorf("forward result = %#v", forward)
	}
	draft, err := service.CreateDraft(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Subject: "Draft", Text: "x"})
	if err != nil {
		t.Fatal(err)
	}
	fromDraft, err := service.SendDraft(t.Context(), draft.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(fromDraft.To, []string{"zach@hackclub.com"}) || fromDraft.Subject != "Draft" {
		t.Errorf("send_draft result = %#v", fromDraft)
	}
}

func TestMessageDetailLeavesOutThreadingHeaders(t *testing.T) {
	service, fake := newService(t)
	id := fake.AddMessage(inboundFromZach, "INBOX")
	original, _ := fake.Message(id)
	fake.AddMessageInThread(original.ThreadID, zachFollowUp, "INBOX")

	thread, err := service.GetThread(t.Context(), original.ThreadID, ThreadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(thread)
	for _, key := range []string{`"references"`, `"message_id_header"`, `"in_reply_to"`} {
		if strings.Contains(string(encoded), key) {
			t.Errorf("get_thread output has %s, which grows with every reply:\n%s", key, encoded)
		}
	}
	withHeaders, err := service.GetMessage(t.Context(), id, GetOptions{IncludeHeaders: true})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(withHeaders.Headers, func(h Header) bool {
		return strings.EqualFold(h.Name, "Message-ID") && h.Value == "<orig-1@mail.gmail.com>"
	}) {
		t.Errorf("include_headers lost Message-ID: %#v", withHeaders.Headers)
	}
}

func TestGetThreadLatest(t *testing.T) {
	service, fake := newService(t)
	first := fake.AddMessage(inboundFromZach, "INBOX")
	original, _ := fake.Message(first)
	followUp := fake.AddMessageInThread(original.ThreadID, zachFollowUp, "INBOX")

	thread, err := service.GetThread(t.Context(), original.ThreadID, ThreadOptions{Latest: 1})
	if err != nil {
		t.Fatal(err)
	}
	if thread.MessageCount != 2 || len(thread.Messages) != 1 || thread.Messages[0].ID != followUp {
		t.Fatalf("latest 1 = count %d, %d messages, want only %s", thread.MessageCount, len(thread.Messages), followUp)
	}
	if got := strings.TrimSpace(thread.Messages[0].Text); got != "Any update?" {
		t.Errorf("latest message not trimmed: %q", got)
	}
	all, err := service.GetThread(t.Context(), original.ThreadID, ThreadOptions{Latest: 5})
	if err != nil || all.MessageCount != 2 || len(all.Messages) != 2 {
		t.Fatalf("latest beyond length = %#v, %v", all, err)
	}
	if got := strings.TrimSpace(all.Messages[0].Text); got != "Here are the numbers." {
		t.Errorf("first message changed: %q", got)
	}
}

func TestReplyArchivesThread(t *testing.T) {
	service, fake := newService(t)
	first := fake.AddMessage(inboundFromZach, "INBOX")
	original, _ := fake.Message(first)
	latest := fake.AddMessageInThread(original.ThreadID, zachFollowUp, "INBOX", "UNREAD")

	result, err := service.Reply(t.Context(), ReplyInput{MessageID: latest, Text: "Done.", ArchiveThread: true})
	if err != nil {
		t.Fatalf("Reply: %v", err)
	}
	if !result.Archived || result.ArchiveError != "" || len(fake.Sent()) != 1 {
		t.Fatalf("result = %#v, sent %d", result, len(fake.Sent()))
	}
	for _, id := range []string{first, latest} {
		if message, _ := fake.Message(id); slices.Contains(message.LabelIDs, "INBOX") {
			t.Errorf("%s still in inbox: %v", id, message.LabelIDs)
		}
	}
}

func TestBlockedReplyDoesNotArchive(t *testing.T) {
	for name, input := range map[string]ReplyInput{
		"sender": {},
		"to":     {To: []string{"someone@example.com"}},
		"cc":     {To: []string{"zach@hackclub.com"}, Cc: []string{"someone@example.com"}},
		"bcc":    {To: []string{"zach@hackclub.com"}, Bcc: []string{"someone@example.com"}},
	} {
		t.Run(name, func(t *testing.T) {
			service, fake := newService(t)
			id := fake.AddMessage(inboundFromStranger, "INBOX")
			input.MessageID, input.Text, input.ArchiveThread = id, "sure", true
			_, err := service.Reply(t.Context(), input)
			assertBlocked(t, fake, err)
			if message, _ := fake.Message(id); !slices.Contains(message.LabelIDs, "INBOX") {
				t.Errorf("blocked reply archived the thread: %v", message.LabelIDs)
			}
		})
	}
}

// plainTextPart returns the decoded text/plain body of a composed message.
func plainTextPart(t *testing.T, raw []byte) string {
	t.Helper()
	message, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	var find func(contentType string, body io.Reader) (string, bool)
	find = func(contentType string, body io.Reader) (string, bool) {
		mediaType, params, err := mime.ParseMediaType(contentType)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(mediaType, "multipart/") {
			if mediaType != "text/plain" {
				return "", false
			}
			data, err := io.ReadAll(body)
			if err != nil {
				t.Fatal(err)
			}
			return string(data), true
		}
		reader := multipart.NewReader(body, params["boundary"])
		for {
			part, err := reader.NextPart()
			if err == io.EOF {
				return "", false
			}
			if err != nil {
				t.Fatal(err)
			}
			if text, ok := find(part.Header.Get("Content-Type"), part); ok {
				return text, true
			}
		}
	}
	text, ok := find(message.Header.Get("Content-Type"), message.Body)
	if !ok {
		t.Fatalf("no text/plain part:\n%s", raw)
	}
	return strings.ReplaceAll(text, "\r\n", "\n")
}

const htmlOnlyBody = `<div style="font-family:system-ui"><p>Your feed is <b>live</b>.</p>` +
	`<p><a href="https://example.com/feed.xml" style="color:#fff">Open the feed</a></p>` +
	`<ul><li>Odd Lots</li><li>Acquired</li></ul>` +
	`<table><tr><th>Show</th><th>Episodes</th></tr><tr><td>Odd Lots</td><td>5</td></tr></table>` +
	`<p>Nothing needed from you.</p></div>`

// Agents write every reply in HTML. When they leave out text, the plain-text
// alternative is derived from the HTML instead of going out empty.
func TestHTMLOnlyMessagesGetPlainText(t *testing.T) {
	want := []string{
		"Your feed is live.",
		"Open the feed (https://example.com/feed.xml)",
		"- Odd Lots\n- Acquired",
		"Show | Episodes\nOdd Lots | 5",
		"Nothing needed from you.",
	}
	for name, send := range map[string]func(*Service, *gmailfake.Server) error{
		"send": func(service *Service, _ *gmailfake.Server) error {
			_, err := service.Send(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Subject: "Feed", HTML: htmlOnlyBody})
			return err
		},
		"reply": func(service *Service, fake *gmailfake.Server) error {
			id := fake.AddMessage(inboundFromZach, "INBOX")
			_, err := service.Reply(t.Context(), ReplyInput{MessageID: id, HTML: htmlOnlyBody})
			return err
		},
		"reply without quote": func(service *Service, fake *gmailfake.Server) error {
			id := fake.AddMessage(inboundFromZach, "INBOX")
			_, err := service.Reply(t.Context(), ReplyInput{MessageID: id, HTML: htmlOnlyBody, OmitQuote: true})
			return err
		},
		"forward": func(service *Service, fake *gmailfake.Server) error {
			id := fake.AddMessage(inboundFromZach, "INBOX")
			_, err := service.Forward(t.Context(), ForwardInput{MessageID: id, To: []string{"zach@hackclub.com"}, HTML: htmlOnlyBody})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			service, fake := newService(t)
			if err := send(service, fake); err != nil {
				t.Fatal(err)
			}
			text := plainTextPart(t, fake.Sent()[0])
			for _, line := range want {
				if !strings.Contains(text, line) {
					t.Errorf("text part missing %q:\n%s", line, text)
				}
			}
			if strings.Contains(text, "<p") || strings.Contains(text, "href") {
				t.Errorf("text part has markup:\n%s", text)
			}
			if !strings.HasPrefix(text, "Your feed is live.") {
				t.Errorf("text part should open with the note:\n%s", text)
			}
		})
	}
}

func TestHTMLOnlyMessagesStillGated(t *testing.T) {
	for name, outgoing := range map[string]Outgoing{
		"to":  {To: []string{"someone@example.com"}},
		"cc":  {To: []string{"zach@hackclub.com"}, Cc: []string{"someone@example.com"}},
		"bcc": {To: []string{"zach@hackclub.com"}, Bcc: []string{"someone@example.com"}},
	} {
		t.Run(name, func(t *testing.T) {
			service, fake := newService(t)
			outgoing.Subject, outgoing.HTML = "Feed", htmlOnlyBody
			_, err := service.Send(t.Context(), outgoing)
			assertBlocked(t, fake, err)
		})
	}
}

func TestExplicitTextIsKept(t *testing.T) {
	service, fake := newService(t)
	if _, err := service.Send(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Subject: "Feed", Text: "Short version.", HTML: htmlOnlyBody}); err != nil {
		t.Fatal(err)
	}
	if text := plainTextPart(t, fake.Sent()[0]); text != "Short version." {
		t.Fatalf("text part = %q", text)
	}
}

func TestPlainBodyBlockEnds(t *testing.T) {
	cases := []struct {
		name string
		html string
		want string
	}{
		{
			name: "blockquote followed by paragraph link",
			html: `<p>a:</p><blockquote>Hi there.</blockquote><p><a href="https://x">Approve</a></p>`,
			want: "a:\n\nHi there.\n\nApprove (https://x)",
		},
		{
			name: "adjacent divs use single newline",
			html: `<div>a</div><div>b</div>`,
			want: "a\nb",
		},
		{
			name: "pre followed by paragraph",
			html: `<pre>line 1` + "\n" + `line 2</pre><p>after</p>`,
			want: "line 1\nline 2\n\nafter",
		},
		{
			name: "adjacent sections separated by blank line",
			html: `<section>first</section><section>second</section>`,
			want: "first\n\nsecond",
		},
		{
			name: "table rows use single newline",
			html: `<table><tr><td>a</td><td>b</td></tr><tr><td>c</td><td>d</td></tr></table>`,
			want: "a | b\nc | d",
		},
		{
			name: "hr variants add blank line",
			html: `one<hr>two<hr/>three<hr />four<HR class="sep" />five`,
			want: "one\n\ntwo\n\nthree\n\nfour\n\nfive",
		},
		{
			name: "nested and adjacent blocks collapse extra blank lines",
			html: `<p>a</p><blockquote><p>Hi there.</p></blockquote><hr><p>b</p>`,
			want: "a\n\nHi there.\n\nb",
		},
		{
			name: "div followed by blockquote and div",
			html: `<div>intro</div><blockquote>quoted text</blockquote><div>outro</div>`,
			want: "intro\nquoted text\n\noutro",
		},
		{
			name: "uppercase closing tags with whitespace",
			html: `<BLOCKQUOTE>Quoted.</BLOCKQUOTE ><SECTION>Next.</SECTION >`,
			want: "Quoted.\n\nNext.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := plainBody("", tc.html); got != tc.want {
				t.Errorf("plainBody(%q)\n got: %q\nwant: %q", tc.html, got, tc.want)
			}
		})
	}
}

// Gmail stores text bodies with CRLF line endings; agents get plain LF.
func TestMessageTextUsesLF(t *testing.T) {
	service, fake := newService(t)
	id := fake.AddMessage("From: zach@hackclub.com\nTo: zrl-bot@hackclub.com\nSubject: Lines\nContent-Type: text/plain; charset=utf-8\n\nFirst line.\n\nSecond line.\n", "INBOX")
	message, err := service.GetMessage(t.Context(), id, GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(message.Text, "\r") || !strings.Contains(message.Text, "First line.\n\nSecond line.") {
		t.Fatalf("text = %q", message.Text)
	}
}

// newServiceWith builds a service with its own allowlist and style-checked
// recipients.
func newServiceWith(t *testing.T, allowed string, styleChecked ...string) (*Service, *gmailfake.Server) {
	t.Helper()
	fake := gmailfake.New(t, bot)
	allow, err := recipients.ParseAllowlist(allowed)
	if err != nil {
		t.Fatal(err)
	}
	service := New(Config{
		Address:      bot,
		Allowlist:    allow,
		StyleChecked: styleChecked,
		Gmail: func(context.Context) (*gmail.Service, error) {
			return fake.Service(t), nil
		},
	})
	return service, fake
}

// Passing only cc or bcc adds recipients; the reply still goes to whoever
// the default To would have been.
func TestReplyWithOnlyCcOrBccKeepsDefaultTo(t *testing.T) {
	ownMessage := "From: zrl-bot@hackclub.com\nTo: zach@zachlatta.com\nSubject: Task\nMessage-ID: <own-cc@zrl-bot-email-control>\n\nOn it.\n"
	replyToMessage := "From: Stranger <someone@example.com>\nReply-To: zach@zachlatta.com\nTo: zrl-bot@hackclub.com\nSubject: Via form\nMessage-ID: <form-1@example.com>\n\nHi.\n"
	for name, test := range map[string]struct {
		raw     string
		input   ReplyInput
		to, cc  []string
		wantBcc []string
	}{
		"sender, cc":      {raw: inboundFromZach, input: ReplyInput{Cc: []string{"zach@zachlatta.com"}}, to: []string{"zach@hackclub.com"}, cc: []string{"zach@zachlatta.com"}},
		"sender, bcc":     {raw: inboundFromZach, input: ReplyInput{Bcc: []string{"zach@zachlatta.com"}}, to: []string{"zach@hackclub.com"}, wantBcc: []string{"zach@zachlatta.com"}},
		"reply-to, cc":    {raw: replyToMessage, input: ReplyInput{Cc: []string{"zach@hackclub.com"}}, to: []string{"zach@zachlatta.com"}, cc: []string{"zach@hackclub.com"}},
		"own message, cc": {raw: ownMessage, input: ReplyInput{Cc: []string{"zach@hackclub.com"}}, to: []string{"zach@zachlatta.com"}, cc: []string{"zach@hackclub.com"}},
		"own message, bcc": {raw: ownMessage, input: ReplyInput{Bcc: []string{"zach@hackclub.com"}}, to: []string{"zach@zachlatta.com"},
			wantBcc: []string{"zach@hackclub.com"}},
	} {
		t.Run(name, func(t *testing.T) {
			service, fake := newService(t)
			id := fake.AddMessage(test.raw, "INBOX")
			input := test.input
			input.MessageID, input.Text = id, "ok"
			result, err := service.Reply(t.Context(), input)
			if err != nil {
				t.Fatalf("Reply: %v", err)
			}
			if !slices.Equal(result.To, test.to) || !slices.Equal(result.Cc, test.cc) || !slices.Equal(result.Bcc, test.wantBcc) {
				t.Fatalf("to=%v cc=%v bcc=%v, want to=%v cc=%v bcc=%v", result.To, result.Cc, result.Bcc, test.to, test.cc, test.wantBcc)
			}
			if len(fake.Sent()) != 1 {
				t.Fatalf("sent %d", len(fake.Sent()))
			}
		})
	}
}

func TestReplyDraftWithOnlyCcKeepsDefaultTo(t *testing.T) {
	service, fake := newService(t)
	id := fake.AddMessage(inboundFromZach, "INBOX")
	draft, err := service.CreateReplyDraft(t.Context(), ReplyInput{MessageID: id, Cc: []string{"zach@zachlatta.com"}, Text: "ok"})
	if err != nil {
		t.Fatalf("CreateReplyDraft: %v", err)
	}
	if draft.To != "zach@hackclub.com" {
		t.Fatalf("draft to = %q", draft.To)
	}
}

// reply_all with an explicit cc keeps the reply-all Cc and adds to it.
func TestReplyAllMergesExplicitCc(t *testing.T) {
	service, fake := newServiceWith(t, "zach@hackclub.com,zach@zachlatta.com,teammate@example.org")
	id := fake.AddMessage(inboundFromZach, "INBOX")
	result, err := service.Reply(t.Context(), ReplyInput{MessageID: id, ReplyAll: true, Cc: []string{"teammate@example.org", "ZACH@zachlatta.com"}, Text: "ok"})
	if err != nil {
		t.Fatalf("Reply: %v", err)
	}
	if !slices.Equal(result.To, []string{"zach@hackclub.com"}) || !slices.Equal(result.Cc, []string{"zach@zachlatta.com", "teammate@example.org"}) {
		t.Fatalf("to=%v cc=%v", result.To, result.Cc)
	}
}

func TestReplyCcWithStrangerDefaultToSaysPassTo(t *testing.T) {
	service, fake := newService(t)
	id := fake.AddMessage(inboundFromStranger, "INBOX")
	for _, input := range []ReplyInput{{Cc: []string{"zach@hackclub.com"}}, {Bcc: []string{"zach@hackclub.com"}}, {}} {
		input.MessageID, input.Text = id, "ok"
		_, err := service.Reply(t.Context(), input)
		assertBlocked(t, fake, err)
		if err == nil || !strings.Contains(err.Error(), "The default reply recipient is not allowlisted; pass an explicit `to`.") {
			t.Fatalf("err = %v", err)
		}
	}
}

// Every reply path with cc/bcc still blocks a stranger in To, Cc or Bcc,
// whether sending or saving a draft.
func TestReplyWithCcOrBccBlocksStrangers(t *testing.T) {
	for name, input := range map[string]ReplyInput{
		"to":                   {To: []string{"someone@example.com"}, Cc: []string{"zach@zachlatta.com"}},
		"cc":                   {Cc: []string{"someone@example.com"}},
		"bcc":                  {Bcc: []string{"someone@example.com"}},
		"cc and bcc":           {Cc: []string{"zach@zachlatta.com"}, Bcc: []string{"someone@example.com"}},
		"reply_all cc":         {ReplyAll: true, Cc: []string{"someone@example.com"}},
		"reply_all bcc":        {ReplyAll: true, Bcc: []string{"someone@example.com"}},
		"display name in cc":   {Cc: []string{"Zach <someone@example.com>"}},
		"two addresses in bcc": {Bcc: []string{"zach@hackclub.com, someone@example.com"}},
	} {
		t.Run(name, func(t *testing.T) {
			service, fake := newService(t)
			id := fake.AddMessage(inboundFromZach, "INBOX")
			input.MessageID, input.Text = id, "ok"
			_, err := service.Reply(t.Context(), input)
			assertBlocked(t, fake, err)
			_, err = service.CreateReplyDraft(t.Context(), input)
			assertBlocked(t, fake, err)
			if ids := fake.DraftIDs(); len(ids) != 0 {
				t.Fatalf("blocked reply draft stored: %v", ids)
			}
		})
	}
}

func newServiceWithOwners(t *testing.T, allowed string, owners ...string) (*Service, *gmailfake.Server) {
	t.Helper()
	fake := gmailfake.New(t, bot)
	allow, err := recipients.ParseAllowlist(allowed)
	if err != nil {
		t.Fatal(err)
	}
	service := New(Config{
		Address:        bot,
		Allowlist:      allow,
		OwnerAddresses: owners,
		Gmail: func(context.Context) (*gmail.Service, error) {
			return fake.Service(t), nil
		},
	})
	return service, fake
}

func TestReplyOwnerAddresses(t *testing.T) {
	const (
		ownerA   = "owner-a@example.com"
		ownerB   = "owner-b@example.com"
		coworker = "coworker@example.com"
		stranger = "stranger@example.com"
	)

	t.Run("owner-A with To [bot, owner-B] delivers to both owner-A and owner-B", func(t *testing.T) {
		service, fake := newServiceWithOwners(t, ownerA+","+ownerB, ownerA, ownerB)
		id := fake.AddMessage("From: "+ownerA+"\nTo: "+bot+", "+ownerB+"\nSubject: Task\nMessage-ID: <o1@x>\n\nDo it.\n", "INBOX")
		result, err := service.Reply(t.Context(), ReplyInput{MessageID: id, Text: "Done."})
		if err != nil {
			t.Fatalf("Reply: %v", err)
		}
		if !slices.Equal(result.To, []string{ownerA, ownerB}) || len(result.Cc) != 0 {
			t.Fatalf("to=%v cc=%v, want to=[%s %s] cc=[]", result.To, result.Cc, ownerA, ownerB)
		}
	})

	t.Run("third party in Cc is not added (allowlisted or stranger)", func(t *testing.T) {
		service, fake := newServiceWithOwners(t, ownerA+","+ownerB+","+coworker, ownerA, ownerB)
		id := fake.AddMessage("From: "+ownerA+"\nTo: "+bot+", "+ownerB+"\nCc: "+coworker+", "+stranger+"\nSubject: Task\nMessage-ID: <o2@x>\n\nDo it.\n", "INBOX")
		result, err := service.Reply(t.Context(), ReplyInput{MessageID: id, Text: "Done."})
		if err != nil {
			t.Fatalf("Reply: %v", err)
		}
		if !slices.Equal(result.To, []string{ownerA, ownerB}) || len(result.Cc) != 0 {
			t.Fatalf("to=%v cc=%v, want to=[%s %s] cc=[]", result.To, result.Cc, ownerA, ownerB)
		}
	})

	t.Run("explicit to overrides everything", func(t *testing.T) {
		service, fake := newServiceWithOwners(t, ownerA+","+ownerB, ownerA, ownerB)
		id := fake.AddMessage("From: "+ownerA+"\nTo: "+bot+", "+ownerB+"\nSubject: Task\nMessage-ID: <o3@x>\n\nDo it.\n", "INBOX")
		result, err := service.Reply(t.Context(), ReplyInput{MessageID: id, To: []string{ownerA}, Text: "Done."})
		if err != nil {
			t.Fatalf("Reply: %v", err)
		}
		if !slices.Equal(result.To, []string{ownerA}) || len(result.Cc) != 0 {
			t.Fatalf("to=%v cc=%v, want to=[%s] cc=[]", result.To, result.Cc, ownerA)
		}
	})

	t.Run("owner set unset keeps existing behavior", func(t *testing.T) {
		service, fake := newServiceWithOwners(t, ownerA+","+ownerB)
		id := fake.AddMessage("From: "+ownerA+"\nTo: "+bot+", "+ownerB+"\nSubject: Task\nMessage-ID: <o4@x>\n\nDo it.\n", "INBOX")
		result, err := service.Reply(t.Context(), ReplyInput{MessageID: id, Text: "Done."})
		if err != nil {
			t.Fatalf("Reply: %v", err)
		}
		if !slices.Equal(result.To, []string{ownerA}) || len(result.Cc) != 0 {
			t.Fatalf("to=%v cc=%v, want to=[%s] cc=[]", result.To, result.Cc, ownerA)
		}
	})

	t.Run("owner-B not allowlisted is skipped", func(t *testing.T) {
		service, fake := newServiceWithOwners(t, ownerA, ownerA, ownerB)
		id := fake.AddMessage("From: "+ownerA+"\nTo: "+bot+", "+ownerB+"\nSubject: Task\nMessage-ID: <o5@x>\n\nDo it.\n", "INBOX")
		result, err := service.Reply(t.Context(), ReplyInput{MessageID: id, Text: "Done."})
		if err != nil {
			t.Fatalf("Reply: %v", err)
		}
		if !slices.Equal(result.To, []string{ownerA}) || len(result.Cc) != 0 {
			t.Fatalf("to=%v cc=%v, want to=[%s] cc=[]", result.To, result.Cc, ownerA)
		}
	})

	t.Run("create_reply_draft includes other allowlisted owner address", func(t *testing.T) {
		service, fake := newServiceWithOwners(t, ownerA+","+ownerB, ownerA, ownerB)
		id := fake.AddMessage("From: "+ownerA+"\nTo: "+bot+", "+ownerB+"\nSubject: Task\nMessage-ID: <o6@x>\n\nDo it.\n", "INBOX")
		draft, err := service.CreateReplyDraft(t.Context(), ReplyInput{MessageID: id, Text: "Draft."})
		if err != nil {
			t.Fatalf("CreateReplyDraft: %v", err)
		}
		if draft.To != ownerA+", "+ownerB {
			t.Fatalf("draft.To = %q, want %q", draft.To, ownerA+", "+ownerB)
		}
	})

	t.Run("owner-B in Cc is added to To", func(t *testing.T) {
		service, fake := newServiceWithOwners(t, ownerA+","+ownerB, ownerA, ownerB)
		id := fake.AddMessage("From: "+ownerA+"\nTo: "+bot+"\nCc: "+ownerB+"\nSubject: Task\nMessage-ID: <o7@x>\n\nDo it.\n", "INBOX")
		result, err := service.Reply(t.Context(), ReplyInput{MessageID: id, Text: "Done."})
		if err != nil {
			t.Fatalf("Reply: %v", err)
		}
		if !slices.Equal(result.To, []string{ownerA, ownerB}) || len(result.Cc) != 0 {
			t.Fatalf("to=%v cc=%v, want to=[%s %s] cc=[]", result.To, result.Cc, ownerA, ownerB)
		}
	})

	t.Run("case-insensitivity, display names, and deduplication", func(t *testing.T) {
		service, fake := newServiceWithOwners(t, ownerA+","+ownerB, ownerA, ownerB)
		id := fake.AddMessage("From: Owner A <OWNER-A@Example.com>\nTo: Bot <"+bot+">, Owner B <Owner-B@Example.com>, "+ownerA+"\nCc: OWNER-B@EXAMPLE.COM\nSubject: Task\nMessage-ID: <o8@x>\n\nDo it.\n", "INBOX")
		result, err := service.Reply(t.Context(), ReplyInput{MessageID: id, Cc: []string{"owner-b@example.com"}, Text: "Done."})
		if err != nil {
			t.Fatalf("Reply: %v", err)
		}
		if len(result.To) != 2 || !strings.EqualFold(result.To[0], ownerA) || !strings.EqualFold(result.To[1], ownerB) || len(result.Cc) != 0 {
			t.Fatalf("to=%v cc=%v, want 2 deduped owner addresses and empty cc", result.To, result.Cc)
		}
	})

	t.Run("original sender not in owner set does not add owner addresses", func(t *testing.T) {
		service, fake := newServiceWithOwners(t, ownerA+","+ownerB+","+coworker, ownerA, ownerB)
		id := fake.AddMessage("From: "+coworker+"\nTo: "+bot+", "+ownerA+"\nCc: "+ownerB+"\nSubject: Task\nMessage-ID: <o9@x>\n\nHi.\n", "INBOX")
		result, err := service.Reply(t.Context(), ReplyInput{MessageID: id, Text: "Done."})
		if err != nil {
			t.Fatalf("Reply: %v", err)
		}
		if !slices.Equal(result.To, []string{coworker}) || len(result.Cc) != 0 {
			t.Fatalf("to=%v cc=%v, want to=[%s] cc=[]", result.To, result.Cc, coworker)
		}
	})

	t.Run("reply_all keeps its meaning and does not duplicate owner-B in Cc", func(t *testing.T) {
		service, fake := newServiceWithOwners(t, ownerA+","+ownerB+","+coworker, ownerA, ownerB)
		id := fake.AddMessage("From: "+ownerA+"\nTo: "+bot+", "+ownerB+"\nCc: "+coworker+"\nSubject: Task\nMessage-ID: <o10@x>\n\nHi.\n", "INBOX")
		result, err := service.Reply(t.Context(), ReplyInput{MessageID: id, ReplyAll: true, Text: "Done."})
		if err != nil {
			t.Fatalf("Reply: %v", err)
		}
		if !slices.Equal(result.To, []string{ownerA, ownerB}) || !slices.Equal(result.Cc, []string{coworker}) {
			t.Fatalf("to=%v cc=%v, want to=[%s %s] cc=[%s]", result.To, result.Cc, ownerA, ownerB, coworker)
		}
	})

	t.Run("reply_all still blocks non-allowlisted recipients", func(t *testing.T) {
		service, fake := newServiceWithOwners(t, ownerA+","+ownerB, ownerA, ownerB)
		id := fake.AddMessage("From: "+ownerA+"\nTo: "+bot+", "+ownerB+"\nCc: "+stranger+"\nSubject: Task\nMessage-ID: <o11@x>\n\nHi.\n", "INBOX")
		_, err := service.Reply(t.Context(), ReplyInput{MessageID: id, ReplyAll: true, Text: "Done."})
		assertBlocked(t, fake, err)
	})

	t.Run("stranger in explicit To, Cc, or Bcc is still blocked with owner addresses set", func(t *testing.T) {
		for name, input := range map[string]ReplyInput{
			"to":  {To: []string{stranger}},
			"cc":  {Cc: []string{stranger}},
			"bcc": {Bcc: []string{stranger}},
		} {
			t.Run(name, func(t *testing.T) {
				service, fake := newServiceWithOwners(t, ownerA+","+ownerB, ownerA, ownerB)
				id := fake.AddMessage("From: "+ownerA+"\nTo: "+bot+", "+ownerB+"\nSubject: Task\nMessage-ID: <o12@x>\n\nHi.\n", "INBOX")
				input.MessageID, input.Text = id, "ok"
				_, err := service.Reply(t.Context(), input)
				assertBlocked(t, fake, err)
				_, err = service.CreateReplyDraft(t.Context(), input)
				assertBlocked(t, fake, err)
			})
		}
	})
}
