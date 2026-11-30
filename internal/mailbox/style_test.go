package mailbox

import (
	"slices"
	"testing"

	"github.com/zachlatta/zrl-bot-email-control/internal/gmailfake"
)

const wantEmDashWarning = "Style: em dash in mail to Zach. Next time use a comma, colon or period."

// styleService allowlists both test addresses but style-checks only one, so
// tests can tell a style-checked recipient from an ordinary one.
func styleService(t *testing.T) (*Service, *gmailfake.Server) {
	t.Helper()
	return newServiceWith(t, "zach@hackclub.com,zach@zachlatta.com", "Zach@HackClub.com")
}

const inboundWithEmDash = `From: Zach Latta <zach@hackclub.com>
To: zrl-bot@hackclub.com
Subject: Plans — next week
Message-ID: <dash-1@mail.gmail.com>
Date: Thu, 08 Oct 2026 10:00:00 -0400
Content-Type: multipart/alternative; boundary="alt"

--alt
Content-Type: text/plain; charset=utf-8

Monday works — Tuesday too.
--alt
Content-Type: text/html; charset=utf-8

<p>Monday works &mdash; Tuesday &#8212; too.</p>
--alt--
`

func TestEmDashWarning(t *testing.T) {
	for name, test := range map[string]struct {
		send func(*Service, *gmailfake.Server) (SendResult, error)
		warn bool
	}{
		"send text": {warn: true, send: func(s *Service, _ *gmailfake.Server) (SendResult, error) {
			return s.Send(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Subject: "Hi", Text: "Done — shipped."})
		}},
		"send subject": {warn: true, send: func(s *Service, _ *gmailfake.Server) (SendResult, error) {
			return s.Send(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Subject: "Done — shipped", Text: "Yes."})
		}},
		"send html &mdash;": {warn: true, send: func(s *Service, _ *gmailfake.Server) (SendResult, error) {
			return s.Send(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Subject: "Hi", HTML: "<p>Done &mdash; shipped.</p>"})
		}},
		"send html &MDash; any case": {warn: true, send: func(s *Service, _ *gmailfake.Server) (SendResult, error) {
			return s.Send(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Subject: "Hi", HTML: "<p>Done &MDASH; shipped.</p>"})
		}},
		"send html &#8212;": {warn: true, send: func(s *Service, _ *gmailfake.Server) (SendResult, error) {
			return s.Send(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Subject: "Hi", HTML: "<p>Done &#8212; shipped.</p>"})
		}},
		"send html &#x2014;": {warn: true, send: func(s *Service, _ *gmailfake.Server) (SendResult, error) {
			return s.Send(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Subject: "Hi", HTML: "<p>Done &#X2014; shipped.</p>"})
		}},
		"send cc": {warn: true, send: func(s *Service, _ *gmailfake.Server) (SendResult, error) {
			return s.Send(t.Context(), Outgoing{To: []string{"zach@zachlatta.com"}, Cc: []string{"ZACH@hackclub.com"}, Subject: "Hi", Text: "a — b"})
		}},
		"send clean": {send: func(s *Service, _ *gmailfake.Server) (SendResult, error) {
			return s.Send(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Subject: "Hi - there", Text: "Done, shipped. a–b ranges use en dashes."})
		}},
		"send other recipient": {send: func(s *Service, _ *gmailfake.Server) (SendResult, error) {
			return s.Send(t.Context(), Outgoing{To: []string{"zach@zachlatta.com"}, Subject: "Hi", Text: "Done — shipped."})
		}},
		"send bcc only": {send: func(s *Service, _ *gmailfake.Server) (SendResult, error) {
			return s.Send(t.Context(), Outgoing{To: []string{"zach@zachlatta.com"}, Bcc: []string{"zach@hackclub.com"}, Subject: "Hi", Text: "Done — shipped."})
		}},
		"reply with dash": {warn: true, send: func(s *Service, fake *gmailfake.Server) (SendResult, error) {
			return s.Reply(t.Context(), ReplyInput{MessageID: fake.AddMessage(inboundFromZach, "INBOX"), Text: "Got it — thanks."})
		}},
		"reply quoting a dash": {send: func(s *Service, fake *gmailfake.Server) (SendResult, error) {
			return s.Reply(t.Context(), ReplyInput{MessageID: fake.AddMessage(inboundWithEmDash, "INBOX"), Text: "Got it, thanks.", HTML: "<p>Got it, thanks.</p>"})
		}},
		"forward with dash in note": {warn: true, send: func(s *Service, fake *gmailfake.Server) (SendResult, error) {
			return s.Forward(t.Context(), ForwardInput{MessageID: fake.AddMessage(inboundFromZach, "INBOX"), To: []string{"zach@hackclub.com"}, HTML: "<p>FYI &mdash; see below.</p>"})
		}},
		"forward of a dash": {send: func(s *Service, fake *gmailfake.Server) (SendResult, error) {
			return s.Forward(t.Context(), ForwardInput{MessageID: fake.AddMessage(inboundWithEmDash, "INBOX"), To: []string{"zach@hackclub.com"}, Text: "FYI."})
		}},
		"send_draft with dash": {warn: true, send: func(s *Service, _ *gmailfake.Server) (SendResult, error) {
			draft, err := s.CreateDraft(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Subject: "Hi", Text: "Done — shipped.", HTML: "<p>Done &mdash; shipped.</p>"})
			if err != nil {
				return SendResult{}, err
			}
			return s.SendDraft(t.Context(), draft.ID)
		}},
		"send_draft html entity": {warn: true, send: func(s *Service, _ *gmailfake.Server) (SendResult, error) {
			draft, err := s.CreateDraft(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Subject: "Hi", HTML: "<p>Done &#8212; shipped.</p>"})
			if err != nil {
				return SendResult{}, err
			}
			return s.SendDraft(t.Context(), draft.ID)
		}},
		"send_draft reply quoting a dash": {send: func(s *Service, fake *gmailfake.Server) (SendResult, error) {
			draft, err := s.CreateReplyDraft(t.Context(), ReplyInput{MessageID: fake.AddMessage(inboundWithEmDash, "INBOX"), Text: "Got it, thanks."})
			if err != nil {
				return SendResult{}, err
			}
			return s.SendDraft(t.Context(), draft.ID)
		}},
		"send_draft to other recipient": {send: func(s *Service, _ *gmailfake.Server) (SendResult, error) {
			draft, err := s.CreateDraft(t.Context(), Outgoing{To: []string{"zach@zachlatta.com"}, Subject: "Hi", Text: "Done — shipped."})
			if err != nil {
				return SendResult{}, err
			}
			return s.SendDraft(t.Context(), draft.ID)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			service, fake := styleService(t)
			result, err := test.send(service, fake)
			if err != nil {
				t.Fatalf("send: %v", err)
			}
			if len(fake.Sent()) != 1 {
				t.Fatalf("sent %d messages, want 1", len(fake.Sent()))
			}
			var want []string
			if test.warn {
				want = []string{wantEmDashWarning}
			}
			if !slices.Equal(result.Warnings, want) {
				t.Fatalf("warnings = %q, want %q", result.Warnings, want)
			}
		})
	}
}

// The warning never changes what is sent: the em dash goes out as written.
func TestEmDashWarningSendsUnchanged(t *testing.T) {
	service, fake := styleService(t)
	if _, err := service.Send(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Subject: "Hi", Text: "Done — shipped."}); err != nil {
		t.Fatal(err)
	}
	if text := plainTextPart(t, fake.Sent()[0]); text != "Done — shipped." {
		t.Fatalf("sent text = %q", text)
	}
}

// Without STYLE_CHECKED_RECIPIENTS nothing is checked.
func TestNoStyleCheckedRecipientsNoWarning(t *testing.T) {
	service, fake := newService(t)
	result, err := service.Send(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Subject: "Hi", Text: "Done — shipped."})
	if err != nil || len(fake.Sent()) != 1 || len(result.Warnings) != 0 {
		t.Fatalf("err=%v sent=%d warnings=%q", err, len(fake.Sent()), result.Warnings)
	}
}

// A stranger is still blocked even when the mail would also warn.
func TestEmDashWarningDoesNotBypassGate(t *testing.T) {
	for name, outgoing := range map[string]Outgoing{
		"to":  {To: []string{"someone@example.com"}},
		"cc":  {To: []string{"zach@hackclub.com"}, Cc: []string{"someone@example.com"}},
		"bcc": {To: []string{"zach@hackclub.com"}, Bcc: []string{"someone@example.com"}},
	} {
		t.Run(name, func(t *testing.T) {
			service, fake := styleService(t)
			outgoing.Subject, outgoing.Text = "Hi", "a — b"
			_, err := service.Send(t.Context(), outgoing)
			assertBlocked(t, fake, err)
		})
	}
}

func TestHasEmDash(t *testing.T) {
	for value, want := range map[string]bool{
		"a — b": true, "&mdash;": true, "&MDash;": true, "&#8212;": true, "&#x2014;": true, "&#X2014;": true,
		"a - b": false, "a – b": false, "&ndash;": false, "&#8211;": false, "": false,
	} {
		if got := hasEmDash(value); got != want {
			t.Errorf("hasEmDash(%q) = %v, want %v", value, got, want)
		}
	}
}
