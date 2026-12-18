package mailbox

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"net/mail"
	"regexp"
	"slices"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/zachlatta/zrl-bot-email-control/internal/mimemsg"
	"github.com/zachlatta/zrl-bot-email-control/internal/recipients"
	"google.golang.org/api/gmail/v1"
)

// AttachmentInput is a file to attach: either inline bytes or a reference to
// an attachment already in the mailbox.
type AttachmentInput struct {
	Filename      string `json:"filename,omitempty" jsonschema:"File name. Required with data_base64; defaults to the original name for references."`
	ContentType   string `json:"content_type,omitempty" jsonschema:"MIME type; guessed from the file name when omitted."`
	DataBase64    string `json:"data_base64,omitempty" jsonschema:"Standard base64 file content."`
	FromMessageID string `json:"from_message_id,omitempty" jsonschema:"Attach an existing attachment from this message ID..."`
	AttachmentID  string `json:"attachment_id,omitempty" jsonschema:"...identified by this attachment_id from get_message."`
	ContentID     string `json:"content_id,omitempty" jsonschema:"Show this file inline in the HTML body: set an ID such as photo1 and put <img src=\"cid:photo1\"> in html. Omit for a regular attachment."`
}

// Outgoing is a new message.
type Outgoing struct {
	To          []string          `json:"to,omitempty" jsonschema:"Bare email addresses. Every To/Cc/Bcc address must be on the allowlist."`
	Cc          []string          `json:"cc,omitempty"`
	Bcc         []string          `json:"bcc,omitempty"`
	ReplyTo     []string          `json:"reply_to,omitempty" jsonschema:"Optional Reply-To addresses (allowlisted). Replies, including reply_to_message on this message, go here."`
	Subject     string            `json:"subject,omitempty"`
	Text        string            `json:"text,omitempty" jsonschema:"Plain-text body. With html, optional: when omitted it is made from the HTML (links keep their URLs)."`
	HTML        string            `json:"html,omitempty" jsonschema:"HTML body. Sent with a plain-text alternative: text, or text made from this HTML."`
	Attachments []AttachmentInput `json:"attachments,omitempty"`
	ThreadID    string            `json:"thread_id,omitempty" jsonschema:"Optional Gmail thread ID to file the message into."`
	// StyleOverride is set by send_email only; drafts are checked when sent.
	StyleOverride string `json:"-"`

	inReplyTo  string
	references string
}

// SendResult identifies a sent message and says who it went to, read from
// the exact bytes Gmail delivered.
type SendResult struct {
	ID       string   `json:"id"`
	ThreadID string   `json:"thread_id"`
	LabelIDs []string `json:"label_ids,omitempty"`
	To       []string `json:"to,omitempty"`
	Cc       []string `json:"cc,omitempty"`
	Bcc      []string `json:"bcc,omitempty"`
	Subject  string   `json:"subject,omitempty"`
	Archived bool     `json:"archived,omitempty" jsonschema:"The thread was archived after sending (archive_thread)."`
	// ArchiveError reports a failed archive_thread. The message was still
	// sent, so it is not an error: failing the call would invite a resend.
	ArchiveError string `json:"archive_error,omitempty" jsonschema:"The reply WAS sent, but archiving the thread failed; do not resend, archive it with modify_thread_labels."`
	// Warnings are style findings that did not stop the send (see
	// style.go). The message was sent unchanged.
	Warnings []string `json:"warnings,omitempty" jsonschema:"Style findings that did not block the send. The message WAS sent; do not resend."`
}

// sendResult describes sent from the raw bytes that were gated and delivered.
func sendResult(sent *gmail.Message, raw []byte) SendResult {
	result := SendResult{ID: sent.Id, ThreadID: sent.ThreadId, LabelIDs: sent.LabelIds}
	if message, err := mail.ReadMessage(bytes.NewReader(raw)); err == nil {
		header := message.Header
		result.To, result.Cc, result.Bcc = addressesOf(header.Get("To")), addressesOf(header.Get("Cc")), addressesOf(header.Get("Bcc"))
		result.Subject = decodeHeader(header.Get("Subject"))
	}
	return result
}

// precheck fails fast, before Gmail is contacted, with a readable error. The
// authoritative check runs again on the composed bytes inside gate.go.
func (s *Service) precheck(addresses ...[]string) error {
	all := slices.Concat(addresses...)
	for _, address := range all {
		parsed, err := mail.ParseAddress(address)
		if err != nil || parsed.Name != "" || !strings.EqualFold(parsed.Address, address) {
			return fmt.Errorf("%w: %q is not a single bare email address", recipients.ErrRecipientNotAllowed, address)
		}
	}
	return s.cfg.Allowlist.CheckAddresses(all)
}

func (s *Service) compose(ctx context.Context, service *gmail.Service, outgoing Outgoing) ([]byte, error) {
	if err := s.precheck(outgoing.To, outgoing.Cc, outgoing.Bcc); err != nil {
		return nil, err
	}
	if len(outgoing.ReplyTo) > 0 {
		if err := s.precheck(outgoing.ReplyTo); err != nil {
			return nil, fmt.Errorf("reply_to: %w", err)
		}
	}
	if outgoing.ThreadID != "" && outgoing.inReplyTo == "" {
		if err := s.threadInto(ctx, service, &outgoing); err != nil {
			return nil, err
		}
	}
	attachments, err := s.loadAttachments(ctx, service, outgoing.Attachments)
	if err != nil {
		return nil, err
	}
	return mimemsg.Compose(mimemsg.Message{
		From: s.cfg.Address, To: outgoing.To, Cc: outgoing.Cc, Bcc: outgoing.Bcc, ReplyTo: outgoing.ReplyTo,
		Subject: outgoing.Subject, Text: plainBody(outgoing.Text, outgoing.HTML), HTML: outgoing.HTML,
		Attachments: attachments, InReplyTo: outgoing.inReplyTo, References: outgoing.references,
	})
}

// threadInto makes a message sent with a thread_id a real reply to the
// thread's latest message. Gmail only keeps a message in the thread when its
// References and Subject match, and recipients' clients thread by
// In-Reply-To/References, so setting the thread ID alone is not enough. An
// empty subject becomes "Re: <thread subject>".
func (s *Service) threadInto(ctx context.Context, service *gmail.Service, outgoing *Outgoing) error {
	thread, err := service.Users.Threads.Get("me", outgoing.ThreadID).Format("metadata").MetadataHeaders("Subject", "Message-ID", "References").Context(ctx).Do()
	if err != nil {
		return fmt.Errorf("thread %s: %w", outgoing.ThreadID, err)
	}
	var latest *gmail.Message
	for _, message := range thread.Messages {
		if !slices.Contains(message.LabelIds, "DRAFT") {
			latest = message
		}
	}
	if latest == nil {
		return nil
	}
	headers := headerMap(latest.Payload)
	messageID := strings.TrimSpace(headers["message-id"])
	outgoing.inReplyTo = messageID
	outgoing.references = strings.TrimSpace(strings.Join(strings.Fields(headers["references"]+" "+messageID), " "))
	if outgoing.Subject == "" {
		outgoing.Subject = replySubject(decodeHeader(headers["subject"]))
	}
	return nil
}

func replySubject(subject string) string {
	if strings.HasPrefix(strings.ToLower(subject), "re:") {
		return subject
	}
	return "Re: " + subject
}

func (s *Service) loadAttachments(ctx context.Context, service *gmail.Service, inputs []AttachmentInput) ([]mimemsg.Attachment, error) {
	var out []mimemsg.Attachment
	for i, input := range inputs {
		switch {
		case input.DataBase64 != "" && input.FromMessageID == "":
			if input.Filename == "" {
				return nil, fmt.Errorf("attachment %d: filename is required with data_base64", i)
			}
			data, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(input.DataBase64), ""))
			if err != nil {
				return nil, fmt.Errorf("attachment %q: data_base64 is not valid base64: %w", input.Filename, err)
			}
			out = append(out, mimemsg.Attachment{Filename: input.Filename, ContentType: input.ContentType, Data: data, ContentID: input.ContentID})
		case input.DataBase64 == "" && input.FromMessageID != "" && input.AttachmentID != "":
			info, data, err := s.fetchAttachment(ctx, service, input.FromMessageID, input.AttachmentID, 0)
			if err != nil {
				return nil, fmt.Errorf("attachment %d: %w", i, err)
			}
			filename, contentType := info.Filename, info.MimeType
			if input.Filename != "" {
				filename = input.Filename
			}
			if input.ContentType != "" {
				contentType = input.ContentType
			}
			out = append(out, mimemsg.Attachment{Filename: filename, ContentType: contentType, Data: data, ContentID: input.ContentID})
		default:
			return nil, fmt.Errorf("attachment %d: give either data_base64 (with filename) or from_message_id with attachment_id", i)
		}
	}
	return out, nil
}

// Send composes and sends a new message.
func (s *Service) Send(ctx context.Context, outgoing Outgoing) (SendResult, error) {
	if err := s.precheck(outgoing.To, outgoing.Cc, outgoing.Bcc); err != nil {
		return SendResult{}, err
	}
	threadID, err := CleanID("thread_id", outgoing.ThreadID)
	if err != nil {
		return SendResult{}, err
	}
	outgoing.ThreadID = threadID
	warnings, err := s.checkStyle(outgoing.To, outgoing.Cc, outgoing.StyleOverride, []string{outgoing.Subject, outgoing.Text}, []string{outgoing.HTML})
	if err != nil {
		return SendResult{}, err
	}
	service, err := s.gmail(ctx)
	if err != nil {
		return SendResult{}, err
	}
	raw, err := s.compose(ctx, service, outgoing)
	if err != nil {
		return SendResult{}, err
	}
	sent, err := s.deliver(ctx, service, raw, outgoing.ThreadID)
	if err != nil {
		return SendResult{}, err
	}
	result := sendResult(sent, raw)
	result.Warnings = warnings
	return result, nil
}

// ReplyInput replies within an existing thread.
type ReplyInput struct {
	MessageID       string            `json:"message_id" jsonschema:"ID of the message being replied to."`
	ReplyAll        bool              `json:"reply_all,omitempty" jsonschema:"Also include the original To and Cc recipients (as Cc). An explicit cc is merged in."`
	To              []string          `json:"to,omitempty" jsonschema:"Replace the default recipients (and reply_all) with these. Omit to reply to the sender (plus any other allowlisted owner address in the original To/Cc when the sender is an owner)."`
	Cc              []string          `json:"cc,omitempty" jsonschema:"Added to the default recipients; does not replace them."`
	Bcc             []string          `json:"bcc,omitempty" jsonschema:"Added to the default recipients; does not replace them."`
	Text            string            `json:"text,omitempty" jsonschema:"Plain-text body. With html, optional: when omitted it is made from the HTML (links keep their URLs)."`
	HTML            string            `json:"html,omitempty" jsonschema:"HTML body. Sent with a plain-text alternative: text, or text made from this HTML."`
	Attachments     []AttachmentInput `json:"attachments,omitempty"`
	OmitQuote       bool              `json:"omit_quote,omitempty" jsonschema:"Do not quote the original message below the reply."`
	SaveAsDraftOnly bool              `json:"-"`
	// ArchiveThread is set by reply_to_message only; drafts never archive.
	ArchiveThread bool `json:"-"`
	// StyleOverride is set by reply_to_message only.
	StyleOverride string `json:"-"`
}

// Reply sends a threaded reply.
func (s *Service) Reply(ctx context.Context, input ReplyInput) (SendResult, error) {
	service, err := s.gmail(ctx)
	if err != nil {
		return SendResult{}, err
	}
	outgoing, err := s.replyOutgoing(ctx, service, input)
	if err != nil {
		return SendResult{}, err
	}
	if err := s.precheck(outgoing.To, outgoing.Cc, outgoing.Bcc); err != nil {
		return SendResult{}, err
	}
	// The subject and quote are the server's; only the agent's body counts.
	warnings, err := s.checkStyle(outgoing.To, outgoing.Cc, input.StyleOverride, []string{input.Text}, []string{input.HTML})
	if err != nil {
		return SendResult{}, err
	}
	raw, err := s.compose(ctx, service, outgoing)
	if err != nil {
		return SendResult{}, err
	}
	sent, err := s.deliver(ctx, service, raw, outgoing.ThreadID)
	if err != nil {
		return SendResult{}, err
	}
	result := sendResult(sent, raw)
	result.Warnings = warnings
	if input.ArchiveThread {
		if err := s.ModifyThread(ctx, sent.ThreadId, nil, []string{"INBOX"}); err != nil {
			result.ArchiveError = err.Error()
		} else {
			result.Archived = true
		}
	}
	return result, nil
}

func (s *Service) replyOutgoing(ctx context.Context, service *gmail.Service, input ReplyInput) (Outgoing, error) {
	messageID, err := CleanID("message_id", input.MessageID)
	if err != nil {
		return Outgoing{}, err
	}
	if messageID == "" {
		return Outgoing{}, errors.New("message_id is required")
	}
	original, err := service.Users.Messages.Get("me", messageID).Format("full").Context(ctx).Do()
	if err != nil {
		return Outgoing{}, err
	}
	headers := headerMap(original.Payload)
	outgoing := Outgoing{To: input.To, Cc: input.Cc, Bcc: input.Bcc, Text: input.Text, HTML: input.HTML, Attachments: input.Attachments, ThreadID: original.ThreadId}
	// An explicit to replaces every derived recipient. Otherwise the reply
	// goes to the default To, and cc/bcc only add to it.
	if len(input.To) == 0 {
		from := addressesOf(headers["from"])
		switch {
		case headers["reply-to"] != "":
			outgoing.To = addressesOf(headers["reply-to"])
		case len(from) == 1 && strings.EqualFold(from[0], s.cfg.Address):
			outgoing.To = addressesOf(headers["to"])
		default:
			outgoing.To = from
		}
		if slices.ContainsFunc(from, s.isOwner) {
			for _, addr := range slices.Concat(addressesOf(headers["to"]), addressesOf(headers["cc"])) {
				if s.isOwner(addr) && s.cfg.Allowlist.Allowed(addr) {
					outgoing.To = append(outgoing.To, addr)
				}
			}
		}
		outgoing.To = s.withoutSelf(dedupe(outgoing.To, nil))
		if len(outgoing.To) > 0 {
			if err := s.cfg.Allowlist.CheckAddresses(outgoing.To); err != nil {
				return Outgoing{}, fmt.Errorf("The default reply recipient is not allowlisted; pass an explicit `to`. (%w)", err)
			}
		}
		if input.ReplyAll {
			replyAll := s.withoutSelf(dedupe(slices.Concat(addressesOf(headers["to"]), addressesOf(headers["cc"])), outgoing.To))
			if len(replyAll) > 0 {
				if err := s.cfg.Allowlist.CheckAddresses(replyAll); err != nil {
					return Outgoing{}, fmt.Errorf("%w; the reply-all recipients are not all allowlisted: drop reply_all or pass an explicit `to`", err)
				}
			}
			outgoing.Cc = slices.Concat(replyAll, input.Cc)
		}
		outgoing.Cc = dedupe(outgoing.Cc, outgoing.To)
	}
	outgoing.Subject = replySubject(decodeHeader(headers["subject"]))
	headerMessageID := strings.TrimSpace(headers["message-id"])
	outgoing.inReplyTo = headerMessageID
	outgoing.references = strings.TrimSpace(strings.Join(strings.Fields(headers["references"]+" "+headerMessageID), " "))
	if !input.OmitQuote {
		body := detail(original, GetOptions{IncludeHTML: true})
		attribution := replyAttribution(headers["date"], decodeHeader(headers["from"]))
		outgoing.Text = strings.TrimRight(plainBody(input.Text, input.HTML), "\n") + "\n\n" + attribution + "\n" + quoteText(body.Text)
		note := input.HTML
		if note == "" {
			note = textToHTML(input.Text)
		}
		quoted := htmlBodyContent(body.HTML)
		if quoted == "" {
			quoted = textToHTML(body.Text)
		}
		outgoing.HTML = note + `<br><div class="gmail_quote"><div dir="ltr" class="gmail_attr">` + html.EscapeString(attribution) + `<br></div><blockquote class="gmail_quote" style="margin:0px 0px 0px 0.8ex;border-left:1px solid rgb(204,204,204);padding-left:1ex">` + quoted + `</blockquote></div>`
	}
	return outgoing, nil
}

// ForwardInput forwards an existing message.
type ForwardInput struct {
	MessageID          string            `json:"message_id"`
	To                 []string          `json:"to" jsonschema:"Recipients; all must be on the allowlist."`
	Cc                 []string          `json:"cc,omitempty"`
	Bcc                []string          `json:"bcc,omitempty"`
	Text               string            `json:"text,omitempty" jsonschema:"Optional note above the forwarded message."`
	HTML               string            `json:"html,omitempty" jsonschema:"Optional HTML note; the text note is made from it when text is omitted."`
	ExcludeAttachments bool              `json:"exclude_attachments,omitempty" jsonschema:"Do not include the original attachments."`
	Attachments        []AttachmentInput `json:"attachments,omitempty" jsonschema:"Extra attachments to add."`
	// StyleOverride is set by forward_message only.
	StyleOverride string `json:"-"`
}

// Forward forwards a message (with its attachments by default).
func (s *Service) Forward(ctx context.Context, input ForwardInput) (SendResult, error) {
	if err := s.precheck(input.To, input.Cc, input.Bcc); err != nil {
		return SendResult{}, err
	}
	service, err := s.gmail(ctx)
	if err != nil {
		return SendResult{}, err
	}
	messageID, err := CleanID("message_id", input.MessageID)
	if err != nil {
		return SendResult{}, err
	}
	original, err := service.Users.Messages.Get("me", messageID).Format("full").Context(ctx).Do()
	if err != nil {
		return SendResult{}, err
	}
	headers := headerMap(original.Payload)
	body := detail(original, GetOptions{IncludeHTML: true})
	subject := decodeHeader(headers["subject"])
	if !strings.HasPrefix(strings.ToLower(subject), "fwd:") {
		subject = "Fwd: " + subject
	}
	var meta strings.Builder
	meta.WriteString(forwardedMarker + "\n")
	for _, field := range []struct{ name, key string }{{"From", "from"}, {"Date", "date"}, {"Subject", "subject"}, {"To", "to"}, {"Cc", "cc"}} {
		if value := decodeHeader(headers[field.key]); value != "" {
			fmt.Fprintf(&meta, "%s: %s\n", field.name, value)
		}
	}
	outgoing := Outgoing{To: input.To, Cc: input.Cc, Bcc: input.Bcc, Subject: subject}
	outgoing.Text = strings.TrimSpace(plainBody(input.Text, input.HTML)+"\n\n") + "\n\n" + meta.String() + "\n" + body.Text
	if input.HTML != "" || body.HTML != "" {
		note := input.HTML
		if note == "" {
			note = "<div>" + strings.ReplaceAll(html.EscapeString(input.Text), "\n", "<br>") + "</div>"
		}
		originalHTML := htmlBodyContent(body.HTML)
		if originalHTML == "" {
			originalHTML = "<pre>" + html.EscapeString(body.Text) + "</pre>"
		}
		outgoing.HTML = note + `<br><div class="gmail_quote">` + strings.ReplaceAll(html.EscapeString(meta.String()), "\n", "<br>") + "<br>" + originalHTML + "</div>"
	}
	if !input.ExcludeAttachments {
		for _, attachment := range body.Attachments {
			outgoing.Attachments = append(outgoing.Attachments, AttachmentInput{FromMessageID: original.Id, AttachmentID: attachment.AttachmentID})
		}
	}
	outgoing.Attachments = append(outgoing.Attachments, input.Attachments...)
	// Only the agent's note counts; the forwarded original is not theirs.
	warnings, err := s.checkStyle(outgoing.To, outgoing.Cc, input.StyleOverride, []string{input.Text}, []string{input.HTML})
	if err != nil {
		return SendResult{}, err
	}
	raw, err := s.compose(ctx, service, outgoing)
	if err != nil {
		return SendResult{}, err
	}
	sent, err := s.deliver(ctx, service, raw, "")
	if err != nil {
		return SendResult{}, err
	}
	result := sendResult(sent, raw)
	result.Warnings = warnings
	return result, nil
}

// forwardedMarker opens the forwarded original in a forward.
const forwardedMarker = "---------- Forwarded message ---------"

// DraftSummary lists a draft.
type DraftSummary struct {
	ID        string `json:"id"`
	MessageID string `json:"message_id"`
	ThreadID  string `json:"thread_id"`
	To        string `json:"to"`
	Subject   string `json:"subject"`
	Snippet   string `json:"snippet"`
}

// Draft is a full draft.
type Draft struct {
	ID      string        `json:"id"`
	Message MessageDetail `json:"message"`
}

func (s *Service) CreateDraft(ctx context.Context, outgoing Outgoing) (DraftSummary, error) {
	return s.saveDraft(ctx, "", outgoing)
}

func (s *Service) UpdateDraft(ctx context.Context, id string, outgoing Outgoing) (DraftSummary, error) {
	if id == "" {
		return DraftSummary{}, errors.New("draft_id is required")
	}
	return s.saveDraft(ctx, id, outgoing)
}

// CreateReplyDraft stores a threaded reply as a draft without sending it.
func (s *Service) CreateReplyDraft(ctx context.Context, input ReplyInput) (DraftSummary, error) {
	service, err := s.gmail(ctx)
	if err != nil {
		return DraftSummary{}, err
	}
	outgoing, err := s.replyOutgoing(ctx, service, input)
	if err != nil {
		return DraftSummary{}, err
	}
	return s.saveDraftWith(ctx, service, "", outgoing)
}

func (s *Service) saveDraft(ctx context.Context, id string, outgoing Outgoing) (DraftSummary, error) {
	if err := s.precheck(outgoing.To, outgoing.Cc, outgoing.Bcc); err != nil {
		return DraftSummary{}, err
	}
	threadID, err := CleanID("thread_id", outgoing.ThreadID)
	if err != nil {
		return DraftSummary{}, err
	}
	outgoing.ThreadID = threadID
	service, err := s.gmail(ctx)
	if err != nil {
		return DraftSummary{}, err
	}
	return s.saveDraftWith(ctx, service, id, outgoing)
}

func (s *Service) saveDraftWith(ctx context.Context, service *gmail.Service, id string, outgoing Outgoing) (DraftSummary, error) {
	raw, err := s.compose(ctx, service, outgoing)
	if err != nil {
		return DraftSummary{}, err
	}
	draft, err := s.storeDraft(ctx, service, id, raw, outgoing.ThreadID)
	if err != nil {
		return DraftSummary{}, err
	}
	summary := DraftSummary{ID: draft.Id, To: strings.Join(outgoing.To, ", "), Subject: outgoing.Subject}
	if draft.Message != nil {
		summary.MessageID, summary.ThreadID = draft.Message.Id, draft.Message.ThreadId
	}
	return summary, nil
}

func (s *Service) ListDrafts(ctx context.Context, maxResults int64) ([]DraftSummary, error) {
	service, err := s.gmail(ctx)
	if err != nil {
		return nil, err
	}
	response, err := service.Users.Drafts.List("me").MaxResults(clampResults(maxResults)).Context(ctx).Do()
	if err != nil {
		return nil, err
	}
	drafts := make([]DraftSummary, len(response.Drafts))
	err = forEachConcurrently(ctx, len(response.Drafts), func(ctx context.Context, i int) error {
		draft, err := service.Users.Drafts.Get("me", response.Drafts[i].Id).Format("full").Context(ctx).Do()
		if err != nil {
			return err
		}
		summary := DraftSummary{ID: draft.Id}
		if draft.Message != nil {
			message := summarize(draft.Message)
			summary.MessageID, summary.ThreadID, summary.To, summary.Subject, summary.Snippet = message.ID, message.ThreadID, message.To, message.Subject, message.Snippet
		}
		drafts[i] = summary
		return nil
	})
	if err != nil {
		return nil, err
	}
	return drafts, nil
}

func (s *Service) GetDraft(ctx context.Context, id string) (Draft, error) {
	service, err := s.gmail(ctx)
	if err != nil {
		return Draft{}, err
	}
	draft, err := service.Users.Drafts.Get("me", id).Format("full").Context(ctx).Do()
	if err != nil {
		return Draft{}, err
	}
	out := Draft{ID: draft.Id}
	if draft.Message != nil {
		out.Message = detail(draft.Message, GetOptions{IncludeHTML: true})
	}
	return out, nil
}

// SendDraft sends a draft's current content, unless it breaks Zach's
// writing rules and styleOverride is empty. It does not call drafts.send:
// it fetches the raw bytes, gates them, sends that exact copy with
// messages.send, and then deletes the draft. Whatever Gmail delivers is
// therefore precisely what was checked.
func (s *Service) SendDraft(ctx context.Context, id, styleOverride string) (SendResult, error) {
	service, err := s.gmail(ctx)
	if err != nil {
		return SendResult{}, err
	}
	raw, threadID, err := rawDraft(ctx, service, id)
	if err != nil {
		return SendResult{}, err
	}
	warnings, err := s.draftStyle(raw, styleOverride)
	if err != nil {
		return SendResult{}, err
	}
	sent, err := s.deliver(ctx, service, raw, threadID)
	if err != nil {
		return SendResult{}, err
	}
	if err := service.Users.Drafts.Delete("me", id).Context(ctx).Do(); err != nil {
		return SendResult{ID: sent.Id, ThreadID: sent.ThreadId, Warnings: warnings}, fmt.Errorf("sent as %s but could not delete draft %s: %w", sent.Id, id, err)
	}
	result := sendResult(sent, raw)
	result.Warnings = warnings
	return result, nil
}

// rawDraft returns a stored draft's exact bytes and its thread ID.
func rawDraft(ctx context.Context, service *gmail.Service, id string) ([]byte, string, error) {
	draft, err := service.Users.Drafts.Get("me", id).Format("raw").Context(ctx).Do()
	if err != nil {
		return nil, "", err
	}
	if draft.Message == nil || draft.Message.Raw == "" {
		return nil, "", fmt.Errorf("draft %s has no content", id)
	}
	raw, err := decodeBase64URL(draft.Message.Raw)
	if err != nil {
		return nil, "", fmt.Errorf("decode draft: %w", err)
	}
	return raw, draft.Message.ThreadId, nil
}

func (s *Service) DeleteDraft(ctx context.Context, id string) error {
	service, err := s.gmail(ctx)
	if err != nil {
		return err
	}
	return service.Users.Drafts.Delete("me", id).Context(ctx).Do()
}

func addressesOf(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	list, err := (&mail.AddressParser{WordDecoder: nil}).ParseList(value)
	if err != nil {
		// Unparseable recipients become a literal that the allowlist rejects.
		return []string{value}
	}
	out := make([]string, 0, len(list))
	for _, address := range list {
		out = append(out, address.Address)
	}
	return out
}

func dedupe(values, exclude []string) []string {
	var out []string
	for _, value := range values {
		if slices.ContainsFunc(out, func(v string) bool { return strings.EqualFold(v, value) }) ||
			slices.ContainsFunc(exclude, func(v string) bool { return strings.EqualFold(v, value) }) {
			continue
		}
		out = append(out, value)
	}
	return out
}

func (s *Service) withoutSelf(values []string) []string {
	return slices.DeleteFunc(values, func(v string) bool { return strings.EqualFold(v, s.cfg.Address) })
}

func (s *Service) isOwner(address string) bool {
	return slices.ContainsFunc(s.cfg.OwnerAddresses, func(owner string) bool {
		return strings.EqualFold(owner, address)
	})
}

// zachLocation is Zach's zone: reply attributions and every returned date use it.
var zachLocation = func() *time.Location {
	location, err := time.LoadLocation("America/New_York")
	if err != nil {
		return time.UTC
	}
	return location
}()

// replyAttribution formats the "On ..., X wrote:" line the way Gmail does,
// in Eastern time, falling back to the raw Date header if it does not parse.
func replyAttribution(dateHeader, from string) string {
	when := strings.TrimSpace(dateHeader)
	if parsed, err := mail.ParseDate(when); err == nil {
		when = parsed.In(zachLocation).Format("Mon, Jan 2, 2006 at 3:04 PM")
	}
	return fmt.Sprintf("On %s %s wrote:", when, from)
}

// textToHTML renders a plain-text body as simple HTML: blank lines separate
// paragraphs, single newlines become <br>.
func textToHTML(text string) string {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	if text == "" {
		return ""
	}
	var out strings.Builder
	for _, paragraph := range strings.Split(text, "\n\n") {
		paragraph = strings.Trim(paragraph, "\n")
		if paragraph == "" {
			continue
		}
		out.WriteString("<div>" + strings.ReplaceAll(html.EscapeString(paragraph), "\n", "<br>") + "</div><div><br></div>")
	}
	return strings.TrimSuffix(out.String(), "<div><br></div>")
}

var (
	htmlLink       = regexp.MustCompile(`(?is)<a\s[^>]*?href\s*=\s*["']([^"']*)["'][^>]*>(.*?)</a\s*>`)
	htmlListItem   = regexp.MustCompile(`(?i)<li(\s[^>]*)?>`)
	htmlCellJoin   = regexp.MustCompile(`(?i)</t[dh]\s*>\s*(<t[dh](\s[^>]*)?>)`)
	htmlBlockEnd   = regexp.MustCompile(`(?i)(</(p|h[1-6]|ul|ol|table|blockquote|pre|section)\s*>|<hr(\s[^>]*)?/?>)`)
	htmlListOpener = regexp.MustCompile(`(?i)<(ul|ol)(\s[^>]*)?>`)
)

// plainBody is the text/plain body of an outgoing message: the agent's text,
// or, when it wrote only HTML, that HTML as readable text. Links keep their
// URL, list items become "- " lines and table cells are joined with " | ".
func plainBody(text, htmlBody string) string {
	if text != "" || htmlBody == "" {
		return text
	}
	value := htmlLink.ReplaceAllStringFunc(htmlBody, func(link string) string {
		match := htmlLink.FindStringSubmatch(link)
		href, label := html.UnescapeString(match[1]), match[2]
		shown := strings.TrimSpace(htmlToText(label))
		if href == "" || strings.HasPrefix(strings.ToLower(href), "cid:") || shown == href || strings.TrimPrefix(href, "mailto:") == shown {
			return label
		}
		return label + " (" + match[1] + ")"
	})
	value = htmlListOpener.ReplaceAllString(value, "\n")
	value = htmlListItem.ReplaceAllString(value, "- ")
	value = htmlCellJoin.ReplaceAllString(value, " | $1")
	value = htmlBlockEnd.ReplaceAllString(value, "\n\n")
	return htmlToText(value)
}

// htmlBodyContent returns what is inside <body>, so a quoted message does not
// nest a whole <html> document inside the reply.
func htmlBodyContent(document string) string {
	lower := strings.ToLower(document)
	start := strings.Index(lower, "<body")
	if start < 0 {
		return strings.TrimSpace(document)
	}
	open := strings.Index(lower[start:], ">")
	if open < 0 {
		return strings.TrimSpace(document)
	}
	content := document[start+open+1:]
	if end := strings.LastIndex(strings.ToLower(content), "</body>"); end >= 0 {
		content = content[:end]
	}
	return strings.TrimSpace(content)
}

func quoteText(text string) string {
	lines := strings.Split(strings.TrimRight(strings.ReplaceAll(text, "\r\n", "\n"), "\n"), "\n")
	for i, line := range lines {
		if line == "" {
			lines[i] = ">"
		} else {
			lines[i] = "> " + line
		}
	}
	return strings.Join(lines, "\n")
}
