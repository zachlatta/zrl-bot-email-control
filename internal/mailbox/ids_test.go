package mailbox

import (
	"strings"
	"testing"
)

// Agents pass IDs as they saw them elsewhere: "thread:<id>", "message:<id>".
func TestIDPrefixesAreStripped(t *testing.T) {
	service, fake := newService(t)
	ctx := t.Context()
	id := fake.AddMessage(inboundFromZach, "INBOX", "UNREAD")
	original, _ := fake.Message(id)

	message, err := service.GetMessage(ctx, "message:"+id, GetOptions{})
	if err != nil || message.ID != id {
		t.Fatalf("GetMessage(message:id) = %q, %v", message.ID, err)
	}
	thread, err := service.GetThread(ctx, " thread:"+original.ThreadID+" ", ThreadOptions{})
	if err != nil || thread.ID != original.ThreadID {
		t.Fatalf("GetThread(thread:id) = %q, %v", thread.ID, err)
	}
	if err := service.ModifyMessages(ctx, []string{"message:" + id}, nil, []string{"UNREAD"}); err != nil {
		t.Fatalf("ModifyMessages: %v", err)
	}
	if err := service.ModifyThread(ctx, "thread:"+original.ThreadID, []string{"STARRED"}, nil); err != nil {
		t.Fatalf("ModifyThread: %v", err)
	}
	if _, err := service.GetAttachment(ctx, AttachmentRequest{MessageID: "message:" + id, AttachmentID: message.Attachments[0].AttachmentID}); err != nil {
		t.Fatalf("GetAttachment: %v", err)
	}
	reply, err := service.Reply(ctx, ReplyInput{MessageID: "message:" + id, Text: "ok", OmitQuote: true})
	if err != nil || reply.ThreadID != original.ThreadID {
		t.Fatalf("Reply(message:id) = %#v, %v", reply, err)
	}
	if _, err := service.Forward(ctx, ForwardInput{MessageID: "message:" + id, To: []string{"zach@hackclub.com"}}); err != nil {
		t.Fatalf("Forward: %v", err)
	}
	sent, err := service.Send(ctx, Outgoing{To: []string{"zach@hackclub.com"}, Text: "more", ThreadID: "thread:" + original.ThreadID,
		Attachments: []AttachmentInput{{FromMessageID: "message:" + id, AttachmentID: message.Attachments[0].AttachmentID}}})
	if err != nil || sent.ThreadID != original.ThreadID {
		t.Fatalf("Send into thread:id = %#v, %v", sent, err)
	}
	if _, err := service.CreateDraft(ctx, Outgoing{To: []string{"zach@hackclub.com"}, Text: "d", ThreadID: "thread:" + original.ThreadID}); err != nil {
		t.Fatalf("CreateDraft into thread:id: %v", err)
	}
	if _, err := service.CreateReplyDraft(ctx, ReplyInput{MessageID: "message:" + id, Text: "d"}); err != nil {
		t.Fatalf("CreateReplyDraft(message:id): %v", err)
	}
	if err := service.Archive(ctx, []string{"message:" + id}); err != nil {
		t.Fatalf("Archive: %v", err)
	}
	if err := service.Trash(ctx, []string{"message:" + id}); err != nil {
		t.Fatalf("Trash: %v", err)
	}
	if err := service.Untrash(ctx, []string{"message:" + id}); err != nil {
		t.Fatalf("Untrash: %v", err)
	}
	if err := service.TrashThread(ctx, "thread:"+original.ThreadID, true); err != nil {
		t.Fatalf("TrashThread: %v", err)
	}
	if err := service.DeletePermanently(ctx, []string{"message:" + id}); err != nil {
		t.Fatalf("DeletePermanently: %v", err)
	}
}

// Warehouse-style "account|id" IDs are refused with a pointer to the right ID.
func TestWarehouseIDsAreRefused(t *testing.T) {
	service, fake := newService(t)
	ctx := t.Context()
	id := fake.AddMessage(inboundFromZach, "INBOX")
	original, _ := fake.Message(id)
	for name, call := range map[string]func() error{
		"get_message": func() error { _, err := service.GetMessage(ctx, "zrl-bot@hackclub.com|"+id, GetOptions{}); return err },
		"get_thread": func() error {
			_, err := service.GetThread(ctx, "zrl-bot@hackclub.com|"+original.ThreadID, ThreadOptions{})
			return err
		},
		"reply": func() error {
			_, err := service.Reply(ctx, ReplyInput{MessageID: "acct|" + id, Text: "x"})
			return err
		},
		"forward": func() error {
			_, err := service.Forward(ctx, ForwardInput{MessageID: "acct|" + id, To: []string{"zach@hackclub.com"}})
			return err
		},
		"send thread_id": func() error {
			_, err := service.Send(ctx, Outgoing{To: []string{"zach@hackclub.com"}, Text: "x", ThreadID: "acct|" + original.ThreadID})
			return err
		},
		"modify":        func() error { return service.ModifyMessages(ctx, []string{"acct|" + id}, nil, []string{"UNREAD"}) },
		"modify thread": func() error { return service.ModifyThread(ctx, "acct|"+original.ThreadID, nil, []string{"INBOX"}) },
		"trash":         func() error { return service.Trash(ctx, []string{"acct|" + id}) },
	} {
		t.Run(name, func(t *testing.T) {
			err := call()
			if err == nil || !strings.Contains(err.Error(), "pass the bare Gmail") || !strings.Contains(err.Error(), "search results") {
				t.Fatalf("err = %v", err)
			}
		})
	}
	if len(fake.Sent()) != 0 {
		t.Fatalf("sent %d", len(fake.Sent()))
	}
}

func TestCleanID(t *testing.T) {
	for in, want := range map[string]string{"abc": "abc", "thread:abc": "abc", "message:abc": "abc", " Thread:abc ": "abc", "MESSAGE:abc": "abc", "": ""} {
		got, err := CleanID("message_id", in)
		if err != nil || got != want {
			t.Errorf("CleanID(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := CleanID("thread_id", "me@example.com|abc"); err == nil || !strings.Contains(err.Error(), "thread_id") {
		t.Errorf("warehouse id err = %v", err)
	}
}
