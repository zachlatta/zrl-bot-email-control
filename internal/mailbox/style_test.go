package mailbox

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/zrl-bot-email-control/internal/gmailfake"
)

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

Monday works — Tuesday too. See 19a2b3c4d5e6f708 and 4f2a9c1 in ~/dev/x with MCP_SECRET.
--alt
Content-Type: text/html; charset=utf-8

<p>Monday works &mdash; Tuesday &#8212; too. See 19a2b3c4d5e6f708.</p>
--alt--
`

// A Gmail message id: 16 lowercase hex digits starting with 1.
const gmailID = "19a2b3c4d5e6f708"

type sendFunc func(*Service, *gmailfake.Server, string) (SendResult, error)

// The four outbound tools, each sending a body the agent wrote to Zach with
// the given style override.
func zachSends(t *testing.T, subject, text, htmlBody string) map[string]sendFunc {
	return map[string]sendFunc{
		"send_email": func(s *Service, _ *gmailfake.Server, override string) (SendResult, error) {
			return s.Send(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Subject: subject, Text: text, HTML: htmlBody, StyleOverride: override})
		},
		"reply_to_message": func(s *Service, fake *gmailfake.Server, override string) (SendResult, error) {
			return s.Reply(t.Context(), ReplyInput{MessageID: fake.AddMessage(inboundFromZach, "INBOX"), Text: text, HTML: htmlBody, StyleOverride: override})
		},
		"forward_message": func(s *Service, fake *gmailfake.Server, override string) (SendResult, error) {
			return s.Forward(t.Context(), ForwardInput{MessageID: fake.AddMessage(inboundFromZach, "INBOX"), To: []string{"zach@hackclub.com"}, Text: text, HTML: htmlBody, StyleOverride: override})
		},
		"send_draft": func(s *Service, _ *gmailfake.Server, override string) (SendResult, error) {
			draft, err := s.CreateDraft(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Subject: subject, Text: text, HTML: htmlBody})
			if err != nil {
				return SendResult{}, err
			}
			return s.SendDraft(t.Context(), draft.ID, override)
		},
	}
}

// assertStyleRefused checks the send failed with a StyleError naming want
// and that Gmail never received a send.
func assertStyleRefused(t *testing.T, fake *gmailfake.Server, err error, want ...string) {
	t.Helper()
	var styleErr *StyleError
	if !errors.As(err, &styleErr) {
		t.Fatalf("err = %v, want a StyleError", err)
	}
	for _, text := range append([]string{"Not sent", "style_override", "check_style"}, want...) {
		if !strings.Contains(err.Error(), text) {
			t.Errorf("refusal %q does not mention %q", err.Error(), text)
		}
	}
	if sent := fake.Sent(); len(sent) != 0 {
		t.Fatalf("refused message reached Gmail: %d sent", len(sent))
	}
	for _, request := range fake.Requests() {
		if strings.Contains(request, "/send") {
			t.Fatalf("refused flow made send request %q", request)
		}
	}
}

func TestStyleRefusesEmDashToZach(t *testing.T) {
	bodies := map[string][3]string{ // subject, text, html
		"text":             {"Hi", "Done — shipped.", ""},
		"html &mdash;":     {"Hi", "", "<p>Done &mdash; shipped.</p>"},
		"html &MDASH;":     {"Hi", "", "<p>Done &MDASH; shipped.</p>"},
		"html &#8212;":     {"Hi", "", "<p>Done &#8212; shipped.</p>"},
		"html &#X2014;":    {"Hi", "", "<p>Done &#X2014; shipped.</p>"},
		"text and html":    {"Hi", "Done — shipped.", "<p>Done &mdash; shipped.</p>"},
		"thirty-three":     {"Hi", strings.Repeat("a — b. ", 33), ""},
		"html only in tag": {"Hi", "Clean.", "<p>Done — shipped.</p>"},
	}
	for body, parts := range bodies {
		for path, send := range zachSends(t, parts[0], parts[1], parts[2]) {
			t.Run(body+"/"+path, func(t *testing.T) {
				service, fake := styleService(t)
				_, err := send(service, fake, "")
				assertStyleRefused(t, fake, err, "em dash", "comma")
			})
		}
	}
}

func TestStyleRefusesEmDashInSubject(t *testing.T) {
	service, fake := styleService(t)
	_, err := service.Send(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Subject: "Done — shipped", Text: "Yes."})
	assertStyleRefused(t, fake, err, "em dash")

	service, fake = styleService(t)
	draft, err := service.CreateDraft(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Subject: "Done — shipped", Text: "Yes."})
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.SendDraft(t.Context(), draft.ID, "")
	assertStyleRefused(t, fake, err, "em dash")
}

func TestStyleRefusesGmailMessageIDToZach(t *testing.T) {
	bodies := map[string][3]string{
		"text":           {"Hi", "Replied to " + gmailID + " already.", ""},
		"text prefixed":  {"Hi", "See message:" + gmailID + ".", ""},
		"html":           {"Hi", "", "<p>Replied to <code>" + gmailID + "</code>.</p>"},
		"thread id line": {"Hi", "thread_id: 18c0ffee12345678", ""},
		"next to a link": {"Hi", "Gmail " + gmailID + " (https://example.com/a).", ""},
	}
	for body, parts := range bodies {
		for path, send := range zachSends(t, parts[0], parts[1], parts[2]) {
			t.Run(body+"/"+path, func(t *testing.T) {
				service, fake := styleService(t)
				_, err := send(service, fake, "")
				assertStyleRefused(t, fake, err, "Gmail message id")
			})
		}
	}
	service, fake := styleService(t)
	_, err := service.Send(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Subject: "Re " + gmailID, Text: "Yes."})
	assertStyleRefused(t, fake, err, "Gmail message id")
}

// The refusal says what to rewrite: the dash with its context and the id.
func TestStyleRefusalNamesWhatToRewrite(t *testing.T) {
	service, fake := styleService(t)
	_, err := service.Send(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Subject: "Hi", Text: "Monday works — Tuesday too. Thread " + gmailID + ". Fixed in 4f2a9c1."})
	assertStyleRefused(t, fake, err, "works — Tuesday", gmailID, "commit hash", "4f2a9c1")
}

func TestStyleOverrideSends(t *testing.T) {
	for path, send := range zachSends(t, "Hi", "Ids: "+gmailID+" — as asked.", "") {
		t.Run(path, func(t *testing.T) {
			service, fake := styleService(t)
			result, err := send(service, fake, "Zach asked for the message ids")
			if err != nil {
				t.Fatalf("send with override: %v", err)
			}
			if len(fake.Sent()) != 1 {
				t.Fatalf("sent %d, want 1", len(fake.Sent()))
			}
			if !strings.Contains(plainTextPart(t, fake.Sent()[0]), gmailID+" — as asked.") {
				t.Fatalf("override changed the body: %q", plainTextPart(t, fake.Sent()[0]))
			}
			joined := strings.Join(result.Warnings, "\n")
			for _, want := range []string{"em dash", "Gmail message id", "style_override", "Zach asked for the message ids"} {
				if !strings.Contains(joined, want) {
					t.Errorf("warnings %q do not mention %q", result.Warnings, want)
				}
			}
		})
	}
}

func TestBlankStyleOverrideStillRefuses(t *testing.T) {
	for path, send := range zachSends(t, "Hi", "Done — shipped.", "") {
		t.Run(path, func(t *testing.T) {
			service, fake := styleService(t)
			_, err := send(service, fake, "  \n ")
			assertStyleRefused(t, fake, err, "em dash")
		})
	}
}

// Commit hashes, environment variable names and home-directory paths can be
// false positives, so they only warn: the mail is sent unchanged.
func TestStyleWarnsAndSends(t *testing.T) {
	for name, test := range map[string]struct{ text, want string }{
		"commit hash":  {"Fixed in 4f2a9c1, see 90b7c4dacbb55f2c2075176f87d5e11435f665d2.", "commit hash"},
		"env var":      {"Set ALLOWED_RECIPIENTS and restart.", "environment variable"},
		"home tilde":   {"Saved to ~/dev/notes.md for you.", "home-directory path"},
		"home linux":   {"Saved to /home/alice/dev/notes.md for you.", "home-directory path"},
		"home mac":     {"Saved to /Users/alice/Desktop/x.pdf.", "home-directory path"},
		"home $HOME":   {"Saved to $HOME/x.pdf.", "home-directory path"},
		"html visible": {"", "environment variable"},
	} {
		htmlBody := ""
		if name == "html visible" {
			htmlBody = "<p>Set <code>GOOGLE_OAUTH_CLIENT_JSON</code>.</p>"
		}
		for path, send := range zachSends(t, "Hi", test.text, htmlBody) {
			t.Run(name+"/"+path, func(t *testing.T) {
				service, fake := styleService(t)
				result, err := send(service, fake, "")
				if err != nil {
					t.Fatalf("send: %v", err)
				}
				if len(fake.Sent()) != 1 {
					t.Fatalf("sent %d, want 1", len(fake.Sent()))
				}
				if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], test.want) || !strings.Contains(result.Warnings[0], "Sent anyway") {
					t.Fatalf("warnings = %q, want one about %s", result.Warnings, test.want)
				}
			})
		}
	}
}

func TestStyleCleanMailSendsWithoutWarnings(t *testing.T) {
	for path, send := range zachSends(t, "Hi - there", "Done, shipped. a–b ranges use en dashes. Call 555-0100. Order 1234567890123456. #a1b2c3 is a color. Decade, facade, deadbeef. Thread: https://mail.google.com/mail/u/0/#all/"+gmailID+" and https://files.example.com/123e4567-e89b-12d3-a456-426614174000/x.pdf", "<p style=\"color:#1a2b3c4d\">Done, shipped.</p>") {
		t.Run(path, func(t *testing.T) {
			service, fake := styleService(t)
			result, err := send(service, fake, "")
			if err != nil || len(fake.Sent()) != 1 || len(result.Warnings) != 0 {
				t.Fatalf("err=%v sent=%d warnings=%q", err, len(fake.Sent()), result.Warnings)
			}
		})
	}
}

// Quoted history, forwarded originals and reply subjects are not the
// agent's writing and never count.
func TestStyleIgnoresServerAddedText(t *testing.T) {
	for name, send := range map[string]func(*Service, *gmailfake.Server) (SendResult, error){
		"reply quoting": func(s *Service, fake *gmailfake.Server) (SendResult, error) {
			return s.Reply(t.Context(), ReplyInput{MessageID: fake.AddMessage(inboundWithEmDash, "INBOX"), Text: "Got it, thanks.", HTML: "<p>Got it, thanks.</p>"})
		},
		"forward of": func(s *Service, fake *gmailfake.Server) (SendResult, error) {
			return s.Forward(t.Context(), ForwardInput{MessageID: fake.AddMessage(inboundWithEmDash, "INBOX"), To: []string{"zach@hackclub.com"}, Text: "FYI."})
		},
		"send_draft reply quoting": func(s *Service, fake *gmailfake.Server) (SendResult, error) {
			draft, err := s.CreateReplyDraft(t.Context(), ReplyInput{MessageID: fake.AddMessage(inboundWithEmDash, "INBOX"), Text: "Got it, thanks."})
			if err != nil {
				return SendResult{}, err
			}
			return s.SendDraft(t.Context(), draft.ID, "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			service, fake := styleService(t)
			result, err := send(service, fake)
			if err != nil || len(fake.Sent()) != 1 || len(result.Warnings) != 0 {
				t.Fatalf("err=%v sent=%d warnings=%q", err, len(fake.Sent()), result.Warnings)
			}
		})
	}
}

// Mail that does not go to Zach (by To or Cc) is not checked at all.
func TestStyleIgnoresOtherRecipients(t *testing.T) {
	body := "Done — shipped. " + gmailID + " 4f2a9c1 MCP_SECRET ~/dev/x"
	for name, send := range map[string]func(*Service, *gmailfake.Server) (SendResult, error){
		"send other": func(s *Service, _ *gmailfake.Server) (SendResult, error) {
			return s.Send(t.Context(), Outgoing{To: []string{"zach@zachlatta.com"}, Subject: "Hi — " + gmailID, Text: body})
		},
		"send bcc only": func(s *Service, _ *gmailfake.Server) (SendResult, error) {
			return s.Send(t.Context(), Outgoing{To: []string{"zach@zachlatta.com"}, Bcc: []string{"zach@hackclub.com"}, Subject: "Hi", Text: body})
		},
		"reply other": func(s *Service, fake *gmailfake.Server) (SendResult, error) {
			return s.Reply(t.Context(), ReplyInput{MessageID: fake.AddMessage(inboundFromZach, "INBOX"), To: []string{"zach@zachlatta.com"}, Text: body})
		},
		"forward other": func(s *Service, fake *gmailfake.Server) (SendResult, error) {
			return s.Forward(t.Context(), ForwardInput{MessageID: fake.AddMessage(inboundFromZach, "INBOX"), To: []string{"zach@zachlatta.com"}, Text: body})
		},
		"send_draft other": func(s *Service, _ *gmailfake.Server) (SendResult, error) {
			draft, err := s.CreateDraft(t.Context(), Outgoing{To: []string{"zach@zachlatta.com"}, Subject: "Hi", Text: body})
			if err != nil {
				return SendResult{}, err
			}
			return s.SendDraft(t.Context(), draft.ID, "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			service, fake := styleService(t)
			result, err := send(service, fake)
			if err != nil || len(fake.Sent()) != 1 || len(result.Warnings) != 0 {
				t.Fatalf("err=%v sent=%d warnings=%q", err, len(fake.Sent()), result.Warnings)
			}
		})
	}
}

// Cc to Zach counts like To, in any letter case.
func TestStyleChecksCc(t *testing.T) {
	service, fake := styleService(t)
	_, err := service.Send(t.Context(), Outgoing{To: []string{"zach@zachlatta.com"}, Cc: []string{"ZACH@hackclub.com"}, Subject: "Hi", Text: "a — b"})
	assertStyleRefused(t, fake, err, "em dash")
}

// Without STYLE_CHECKED_RECIPIENTS nothing is checked.
func TestNoStyleCheckedRecipientsNoCheck(t *testing.T) {
	service, fake := newService(t)
	result, err := service.Send(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Subject: "Hi", Text: "Done — shipped. " + gmailID})
	if err != nil || len(fake.Sent()) != 1 || len(result.Warnings) != 0 {
		t.Fatalf("err=%v sent=%d warnings=%q", err, len(fake.Sent()), result.Warnings)
	}
}

// A stranger is still blocked by the allowlist, with or without a style
// override, and Gmail receives nothing.
func TestStyleCheckDoesNotBypassGate(t *testing.T) {
	for name, outgoing := range map[string]Outgoing{
		"to":  {To: []string{"someone@example.com"}},
		"cc":  {To: []string{"zach@hackclub.com"}, Cc: []string{"someone@example.com"}},
		"bcc": {To: []string{"zach@hackclub.com"}, Bcc: []string{"someone@example.com"}},
	} {
		for _, override := range []string{"", "Zach asked"} {
			t.Run(name+"/"+override, func(t *testing.T) {
				service, fake := styleService(t)
				outgoing.Subject, outgoing.Text, outgoing.StyleOverride = "Hi", "a — b", override
				_, err := service.Send(t.Context(), outgoing)
				assertBlocked(t, fake, err)
			})
		}
	}
	for name, input := range map[string]ForwardInput{
		"forward to":  {To: []string{"someone@example.com"}},
		"forward cc":  {To: []string{"zach@hackclub.com"}, Cc: []string{"someone@example.com"}},
		"forward bcc": {To: []string{"zach@hackclub.com"}, Bcc: []string{"someone@example.com"}},
	} {
		t.Run(name, func(t *testing.T) {
			service, fake := styleService(t)
			input.MessageID, input.Text, input.StyleOverride = fake.AddMessage(inboundFromZach, "INBOX"), "a — b", "Zach asked"
			_, err := service.Forward(t.Context(), input)
			assertBlocked(t, fake, err)
		})
	}
	for name, input := range map[string]ReplyInput{
		"reply to":  {To: []string{"someone@example.com"}},
		"reply cc":  {Cc: []string{"someone@example.com"}},
		"reply bcc": {Bcc: []string{"someone@example.com"}},
	} {
		t.Run(name, func(t *testing.T) {
			service, fake := styleService(t)
			input.MessageID, input.Text, input.StyleOverride = fake.AddMessage(inboundFromZach, "INBOX"), "a — b", "Zach asked"
			_, err := service.Reply(t.Context(), input)
			assertBlocked(t, fake, err)
		})
	}
}

func TestCheckStyle(t *testing.T) {
	service, fake := styleService(t)
	report, err := service.CheckStyle(t.Context(), CheckStyleInput{To: []string{"zach@hackclub.com"}, Subject: "Hi", Text: "Done — shipped. Fixed in 4f2a9c1."})
	if err != nil {
		t.Fatal(err)
	}
	if !report.AppliesToZach || !report.WouldRefuse || len(report.Findings) != 2 {
		t.Fatalf("report = %#v", report)
	}
	if !strings.Contains(report.Message, "em dash") || !strings.Contains(report.Message, "commit hash") {
		t.Fatalf("message = %q", report.Message)
	}
	rules := []string{report.Findings[0].Rule, report.Findings[1].Rule}
	if !slices.Equal(rules, []string{"em_dash", "commit_hash"}) || !report.Findings[0].Blocks || report.Findings[1].Blocks {
		t.Fatalf("findings = %#v", report.Findings)
	}

	// No recipients: checked as mail to Zach (a reply to him, say).
	report, err = service.CheckStyle(t.Context(), CheckStyleInput{HTML: "<p>See " + gmailID + ".</p>"})
	if err != nil || !report.AppliesToZach || !report.WouldRefuse {
		t.Fatalf("no recipients: %#v, %v", report, err)
	}
	// Other recipients: findings are listed, but nothing would be refused.
	report, err = service.CheckStyle(t.Context(), CheckStyleInput{To: []string{"zach@zachlatta.com"}, Text: "a — b"})
	if err != nil || report.AppliesToZach || report.WouldRefuse || len(report.Findings) != 1 {
		t.Fatalf("other recipient: %#v, %v", report, err)
	}
	// Clean.
	report, err = service.CheckStyle(t.Context(), CheckStyleInput{To: []string{"zach@hackclub.com"}, Text: "Done, shipped."})
	if err != nil || report.WouldRefuse || len(report.Findings) != 0 {
		t.Fatalf("clean: %#v, %v", report, err)
	}
	// A stored draft is checked the way send_draft checks it.
	draft, err := service.CreateDraft(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Subject: "Hi", Text: "Done — shipped."})
	if err != nil {
		t.Fatal(err)
	}
	report, err = service.CheckStyle(t.Context(), CheckStyleInput{DraftID: draft.ID})
	if err != nil || !report.AppliesToZach || !report.WouldRefuse {
		t.Fatalf("draft: %#v, %v", report, err)
	}
	if _, err := service.CheckStyle(t.Context(), CheckStyleInput{DraftID: draft.ID, Text: "x"}); err == nil {
		t.Fatal("draft_id with a body should be refused")
	}
	if len(fake.Sent()) != 0 {
		t.Fatalf("check_style sent %d messages", len(fake.Sent()))
	}
	for _, request := range fake.Requests() {
		if strings.Contains(request, "/send") {
			t.Fatalf("check_style made send request %q", request)
		}
	}
}

func TestStylePatterns(t *testing.T) {
	for value, want := range map[string]string{
		"a — b": "em_dash", "&mdash;": "em_dash", "&MDash;": "em_dash", "&#8212;": "em_dash", "&#x2014;": "em_dash", "&#X2014;": "em_dash",
		"a - b": "", "a – b": "", "&ndash;": "", "&#8211;": "", "": "",

		gmailID: "gmail_message_id", "18c0ffee12345678": "gmail_message_id", "id=" + gmailID + "&x": "gmail_message_id",
		"1234567890123456":  "",            // all digits: an order number, not an id
		"29a2b3c4d5e6f708":  "commit_hash", // does not start with 1
		"19A2B3C4D5E6F708":  "",            // Gmail ids are lowercase
		"19a2b3c4d5e6f7089": "commit_hash", // 17 digits

		"4f2a9c1": "commit_hash", "90b7c4dacbb55f2c2075176f87d5e11435f665d2": "commit_hash",
		"deadbeef": "", "facade": "", "20261206": "", "#a1b2c3": "", "abc123": "",

		"ALLOWED_RECIPIENTS": "env_var", "MCP_SECRET=x": "env_var", "GOOGLE_OAUTH_CLIENT_JSON": "env_var",
		"ASAP": "", "FYI": "", "snake_case": "", "_PRIVATE": "",

		"~/dev": "home_path", "(~/x)": "home_path", "/home/alice/dev": "home_path", "/Users/alice": "home_path", "$HOME/x": "home_path",
		"a~/b": "", "/home": "", "https://example.com/home/page": "",

		// Links are for clicking, not reading: ids, hashes and paths inside a
		// URL do not count, nor do UUIDs or photo names.
		"(https://mail.google.com/mail/u/0/#all/" + gmailID + ")":                   "",
		"https://files.example.com/123e4567-e89b-12d3-a456-426614174000/index.html": "",
		"https://github.com/x/y/commit/4f2a9c1":                                     "",
		"<https://example.com/?KEY_NAME=1>":                                         "",
		"file:///home/alice/x.pdf":                                                  "",
		"mailto:someone@example.com?subject=4f2a9c1":                                "",
		"www.example.com/4f2a9c1":                                                   "",
		"item ID 00000000-0000-4000-8000-000000000001":                              "",
		"PXL_20260101_120000000.jpg":                                                "",
		"linkedin.com/in/someone-12ab34cd":                                          "",
		"(files.example.co.uk/a/4f2a9c1)":                                           "",
		"version 1.2/4f2a9c1":                                                       "commit_hash",
		"README.md says 4f2a9c1":                                                    "commit_hash",
		"see https://example.com/a and 4f2a9c1":                                     "commit_hash",
	} {
		var rules []string
		for _, finding := range scanStyle([]string{value}, nil) {
			rules = append(rules, finding.Rule)
		}
		var wantRules []string
		if want != "" {
			wantRules = []string{want}
		}
		if !slices.Equal(rules, wantRules) {
			t.Errorf("scanStyle(%q) = %v, want %v", value, rules, wantRules)
		}
	}
}

// HTML is checked as Zach sees it: tag attributes and styles do not count.
func TestStyleScansVisibleHTML(t *testing.T) {
	findings := scanStyle(nil, []string{`<p style="color:#1a2b3c4d" data-id="` + gmailID + `"><a href="https://github.com/x/commit/4f2a9c1">the fix</a></p>`})
	if len(findings) != 0 {
		t.Fatalf("findings = %#v", findings)
	}
	findings = scanStyle(nil, []string{`<p>Thread <b>` + gmailID + `</b></p>`})
	if len(findings) != 1 || findings[0].Rule != "gmail_message_id" || !slices.Equal(findings[0].Examples, []string{gmailID}) {
		t.Fatalf("findings = %#v", findings)
	}
}

func TestStyleFindingCountsAndExamples(t *testing.T) {
	var dashes strings.Builder
	for i := range 33 {
		fmt.Fprintf(&dashes, "Step %d — done.\n\n", i)
	}
	findings := scanStyle([]string{dashes.String()}, []string{"<p>Step 0 &mdash; done.</p>"})
	if len(findings) != 1 || findings[0].Count != 33 || len(findings[0].Examples) != maxStyleExamples {
		t.Fatalf("findings = %#v", findings)
	}
	findings = scanStyle([]string{"4f2a9c1 and 4f2a9c1 again"}, nil)
	if len(findings) != 1 || findings[0].Count != 2 || !slices.Equal(findings[0].Examples, []string{"4f2a9c1"}) {
		t.Fatalf("findings = %#v", findings)
	}
}
