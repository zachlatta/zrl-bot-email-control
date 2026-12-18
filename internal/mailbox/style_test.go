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
		"ARCHIVE_PUBLIC_URL": "env_var", "MCP_SECRET": "env_var", "GH_TOKEN": "env_var", "HTTP_PROXY": "env_var", "S3_REGION": "env_var",
		"print order AB_K7QRTZXW": "", "order AB_PLWMNDKS": "",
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

// The 2026-12-13 mail: the orchestrator stopped at a bot check and handed
// Zach the checkout instead of handing the step to a computer-use worker.
const checkpointHandoff = "Clicking Place your order hit the I am human verification checkpoint, so the order was not placed. You can complete Buy Now directly here: https://www.example.com/dp/B000000000"

const checkpointRefusal = "Not sent: do not hand Zach a checkout or form to finish because of a bot check. Hand that step to a claude/claude-opus-5-5 worker with the openai-computer-use skill and wait for it. If that worker also failed, send again with style_override naming what it tried."

func TestStyleRefusesCheckpointHandoffToZach(t *testing.T) {
	bodies := map[string][3]string{ // subject, text, html
		"2026-12-13 text": {"Parts order", checkpointHandoff, ""},
		"2026-12-13 html": {"Parts order", "", "<p>Clicking <b>Place your order</b> hit the I am human verification checkpoint.</p><p>You can complete <a href=\"https://www.example.com/dp/B000000000\">Buy Now directly here</a>.</p>"},
		"reorder":         {"Reorder", "The site showed a CAPTCHA at checkout. Please place the order yourself from your cart.", ""},
		"upper case":      {"Reorder", "HIT A RECAPTCHA. YOU CAN COMPLETE THE ORDER HERE.", ""},
		"cloudflare":      {"Form", "A Cloudflare challenge stopped the form. Finish it here: https://example.com/form", ""},
		"could not":       {"Order", "I could not finish placing the order: the page asked me to verify you are human.", ""},
		"bot check":       {"Order", "The store's bot check blocked me, so complete the checkout yourself.", ""},
		"solved then new": {"Order", "I solved one CAPTCHA, then hit an anti-bot page. You can complete it here.", ""},
		"never solved":    {"Order", "I never solved the CAPTCHA. You can complete it here.", ""},
	}
	for body, parts := range bodies {
		for path, send := range zachSends(t, parts[0], parts[1], parts[2]) {
			t.Run(body+"/"+path, func(t *testing.T) {
				service, fake := styleService(t)
				_, err := send(service, fake, "")
				assertStyleRefused(t, fake, err, checkpointRefusal)
			})
		}
	}
}

// Only a bot check together with handing the step back to Zach counts.
func TestStyleCheckpointHandoffPatterns(t *testing.T) {
	for value, want := range map[string]bool{
		checkpointHandoff: true,
		"captcha. you can finish the purchase at the link.":                  true,
		"There was a reCAPTCHA; complete the form yourself.":                 true,
		"Hit a verification checkpoint. I couldn’t finish placing the order": true,
		// The 2026-12-10 reorder mails, reworded.
		`The store put up an "I am human" anti-bot page. If you want to finish the order yourself, open your cart (https://example.com/cart) directly.`:               true,
		`Stopped at an "I am human" anti-bot page. To finish placing the order, open your cart (https://example.com/cart), complete the verification, and check out.`: true,
		`Stopped at an anti-bot page. To finish the purchase, open your cart.`:                                                                                        true,
		`Account creation is gated by a Cloudflare challenge. Or open https://example.com/signup yourself to pass Cloudflare.`:                                        true,
		// The 2026-11-30 complaint form mail, reworded.
		"I was not able to submit the web form myself because it is gated by a reCAPTCHA. To file it, open the form below.": true,
		"I could not complete the CAPTCHA, so the worker took over and placed the order.":                                   false,
		// A skill review that only talks about CAPTCHA rules.
		"The CAPTCHA section is untouched for you to rewrite yourself. Section: CAPTCHAs: solve them yourself.": false,
		// A report about the 2026-12-13 handoff, reworded, hands nothing back.
		`"Buy it" stopped at the store's bot check and sent you the link to finish yourself. That is the third day in a row.`: false,
		"The worker hit a CAPTCHA and is retrying to finish the purchase.":                                                    false,
		"Solved the CAPTCHA and placed the order. Arrives Tuesday.":                                                           false,
		"The worker solved the CAPTCHA. You can complete the return form yourself if you want one.":                           false,
		"Passed the bot check and placed the order.":                                                                          false,
		"You can complete the survey here when you have time.":                                                                false,
		"Place the order yourself whenever you like.":                                                                         false,
		"The site has a CAPTCHA on login, so I used the API instead.":                                                         false,
		"Cloudflare blocked nothing. You can complete it here.":                                                               false,
	} {
		got := slices.ContainsFunc(scanStyle([]string{value}, nil), func(f StyleFinding) bool { return f.Rule == "checkpoint_handoff" && f.Blocks })
		if got != want {
			t.Errorf("checkpoint_handoff(%q) = %v, want %v", value, got, want)
		}
	}
}

// A worker with the openai-computer-use skill already tried: style_override
// sends the handoff with a warning that quotes the reason.
func TestStyleOverrideSendsCheckpointHandoff(t *testing.T) {
	reason := "claude-opus-5-5 computer-use worker also hit the checkpoint"
	for path, send := range zachSends(t, "Parts order", checkpointHandoff, "") {
		t.Run(path, func(t *testing.T) {
			service, fake := styleService(t)
			result, err := send(service, fake, reason)
			if err != nil {
				t.Fatalf("send with override: %v", err)
			}
			if len(fake.Sent()) != 1 {
				t.Fatalf("sent %d, want 1", len(fake.Sent()))
			}
			joined := strings.Join(result.Warnings, "\n")
			for _, want := range []string{"bot-check handoff", "style_override", reason} {
				if !strings.Contains(joined, want) {
					t.Errorf("warnings %q do not mention %q", result.Warnings, want)
				}
			}
		})
	}
}

func TestCheckStyleReportsCheckpointHandoff(t *testing.T) {
	service, fake := styleService(t)
	report, err := service.CheckStyle(t.Context(), CheckStyleInput{To: []string{"zach@hackclub.com"}, Text: checkpointHandoff})
	if err != nil {
		t.Fatal(err)
	}
	if !report.WouldRefuse || len(report.Findings) != 1 || report.Findings[0].Rule != "checkpoint_handoff" || !report.Findings[0].Blocks || !strings.Contains(report.Message, checkpointRefusal) {
		t.Fatalf("report = %#v", report)
	}
	// With an em dash too, both are named.
	report, err = service.CheckStyle(t.Context(), CheckStyleInput{Text: checkpointHandoff + " Sorry — the store."})
	if err != nil || !report.WouldRefuse || !strings.Contains(report.Message, checkpointRefusal) || !strings.Contains(report.Message, "em dash") {
		t.Fatalf("with em dash: %#v, %v", report, err)
	}
	draft, err := service.CreateDraft(t.Context(), Outgoing{To: []string{"zach@hackclub.com"}, Subject: "Parts order", Text: checkpointHandoff})
	if err != nil {
		t.Fatal(err)
	}
	report, err = service.CheckStyle(t.Context(), CheckStyleInput{DraftID: draft.ID})
	if err != nil || !report.WouldRefuse || report.Findings[0].Rule != "checkpoint_handoff" {
		t.Fatalf("draft: %#v, %v", report, err)
	}
	report, err = service.CheckStyle(t.Context(), CheckStyleInput{To: []string{"zach@hackclub.com"}, Text: "Solved the CAPTCHA and placed the order."})
	if err != nil || report.WouldRefuse || len(report.Findings) != 0 {
		t.Fatalf("solved: %#v, %v", report, err)
	}
	if len(fake.Sent()) != 0 {
		t.Fatalf("check_style sent %d messages", len(fake.Sent()))
	}
}

// A success note that mentions a solved CAPTCHA sends without warnings.
func TestStyleSolvedCaptchaSends(t *testing.T) {
	for path, send := range zachSends(t, "Parts order", "Solved the CAPTCHA and placed the order. It arrives Tuesday.", "") {
		t.Run(path, func(t *testing.T) {
			service, fake := styleService(t)
			result, err := send(service, fake, "")
			if err != nil || len(fake.Sent()) != 1 || len(result.Warnings) != 0 {
				t.Fatalf("err=%v sent=%d warnings=%q", err, len(fake.Sent()), result.Warnings)
			}
		})
	}
}

// A stranger is still blocked by the allowlist, even with an override for
// the handoff, and Gmail receives nothing.
func TestCheckpointOverrideDoesNotBypassGate(t *testing.T) {
	for name, outgoing := range map[string]Outgoing{
		"to":  {To: []string{"someone@example.com"}},
		"cc":  {To: []string{"zach@hackclub.com"}, Cc: []string{"someone@example.com"}},
		"bcc": {To: []string{"zach@hackclub.com"}, Bcc: []string{"someone@example.com"}},
	} {
		t.Run(name, func(t *testing.T) {
			service, fake := styleService(t)
			outgoing.Subject, outgoing.Text, outgoing.StyleOverride = "Parts order", checkpointHandoff, "worker tried"
			_, err := service.Send(t.Context(), outgoing)
			assertBlocked(t, fake, err)
		})
	}
}

const buriedDecisionFix = "Put the decision first: recommendation, the one-word answer you need and the cost, in under 60 words; detail can follow."

func fillerWords(n int) string {
	words := make([]string, n)
	for i := range n {
		words[i] = fmt.Sprintf("detail%d", i+1)
	}
	return strings.Join(words, " ") + "."
}

func TestStyleRefusesBuriedDecisionToZach(t *testing.T) {
	preamble := fillerWords(299)
	buriedText := preamble + ` Reply "yes" if you want me to proceed with the extra $40 shipping.`
	buriedHTML := "<p>" + preamble + `</p><p>Reply &ldquo;yes&rdquo; if you want me to proceed with the extra $40 shipping.</p>`
	bodies := map[string][3]string{
		"text at word 300": {"Shipping approval", buriedText, ""},
		"html at word 300": {"Shipping approval", "", buriedHTML},
	}
	for body, parts := range bodies {
		for path, send := range zachSends(t, parts[0], parts[1], parts[2]) {
			t.Run(body+"/"+path, func(t *testing.T) {
				service, fake := styleService(t)
				_, err := send(service, fake, "")
				assertStyleRefused(t, fake, err, "buried decision", buriedDecisionFix)
			})
		}
	}
}

func TestStyleBuriedDecisionPassesWhenUpFrontOrReport(t *testing.T) {
	longBody := fillerWords(299)
	upFront := `Reply "yes" if you want me to proceed with the extra $40 shipping. ` + longBody
	longReport := longBody + " Everything completed normally and the summary is attached."
	approveButtonHTML := "<p>" + longBody + `</p><p><a href="https://example.com/approve">Approve</a></p>`
	deadlineReport := longBody + " Please reply no later than Friday with any questions."
	cases := map[string][3]string{
		"ask in first sentence": {"Shipping approval", upFront, ""},
		"long report no ask":    {"Weekly report", longReport, ""},
		"report approve button": {"Weekly report", "", approveButtonHTML},
		"report no later than":  {"Weekly report", deadlineReport, ""},
	}
	for name, parts := range cases {
		for path, send := range zachSends(t, parts[0], parts[1], parts[2]) {
			t.Run(name+"/"+path, func(t *testing.T) {
				service, fake := styleService(t)
				result, err := send(service, fake, "")
				if err != nil || len(fake.Sent()) != 1 || len(result.Warnings) != 0 {
					t.Fatalf("err=%v sent=%d warnings=%q", err, len(fake.Sent()), result.Warnings)
				}
			})
		}
	}
}

func TestStyleBuriedDecisionPatterns(t *testing.T) {
	after80 := fillerWords(80) + " "
	within80 := fillerWords(79) + " "
	for value, want := range map[string]bool{
		after80 + `Reply "yes" if you want me to proceed.`:                true,
		after80 + `reply yes to approve.`:                                 true,
		after80 + `reply "no" to cancel.`:                                 true,
		after80 + `reply no if you want to skip.`:                         true,
		after80 + `Answer yes or no.`:                                     true,
		after80 + `ANSWER "YES" OR "NO".`:                                 true,
		after80 + "Reply \u201cyes\u201d to confirm.":                     true,
		after80 + "Reply \u2018no\u2019 to stop.":                         true,
		after80 + `Reply with "yes" to buy it.`:                           true,
		after80 + `Respond yes or no by Friday.`:                          true,
		within80 + `Reply "yes" if you want me to proceed.`:               false,
		`Reply "yes" to proceed. ` + after80 + `Reply "yes" again.`:       false,
		after80 + `He replied yes yesterday.`:                             false,
		after80 + `She answered no on Monday.`:                            false,
		after80 + `I will reply yesterday's notes.`:                       false,
		after80 + `They will reply nothing until Tuesday.`:                false,
		after80 + `Click Approve below to continue.`:                      false,
		after80 + `Please reply no later than Friday with any questions.`: false,
		after80 + `I will respond no matter what.`:                        false,
		after80 + `The vendor will answer no questions by phone.`:         false,
	} {
		got := slices.ContainsFunc(scanStyle([]string{value}, nil), func(f StyleFinding) bool {
			return f.Rule == "buried_decision" && f.Blocks
		})
		if got != want {
			t.Errorf("buried_decision(%q) = %v, want %v", value[max(0, len(value)-60):], got, want)
		}
	}
}

func TestStyleOverrideSendsBuriedDecision(t *testing.T) {
	body := fillerWords(299) + ` Reply "yes" if you want me to proceed.`
	reason := "Zach asked for the full breakdown before the prompt"
	for path, send := range zachSends(t, "Shipping approval", body, "") {
		t.Run(path, func(t *testing.T) {
			service, fake := styleService(t)
			result, err := send(service, fake, reason)
			if err != nil {
				t.Fatalf("send with override: %v", err)
			}
			if len(fake.Sent()) != 1 {
				t.Fatalf("sent %d, want 1", len(fake.Sent()))
			}
			joined := strings.Join(result.Warnings, "\n")
			for _, want := range []string{"buried decision", "style_override", reason} {
				if !strings.Contains(joined, want) {
					t.Errorf("warnings %q do not mention %q", result.Warnings, want)
				}
			}
		})
	}
}

func TestCheckStyleReportsBuriedDecision(t *testing.T) {
	service, fake := styleService(t)
	buried := fillerWords(299) + ` Reply "yes" if you want me to proceed.`
	report, err := service.CheckStyle(t.Context(), CheckStyleInput{To: []string{"zach@hackclub.com"}, Text: buried})
	if err != nil {
		t.Fatal(err)
	}
	if !report.WouldRefuse || len(report.Findings) != 1 || report.Findings[0].Rule != "buried_decision" || !report.Findings[0].Blocks || report.Findings[0].Fix != buriedDecisionFix {
		t.Fatalf("report = %#v", report)
	}
	if len(fake.Sent()) != 0 {
		t.Fatalf("check_style sent %d messages", len(fake.Sent()))
	}
}

func TestBuriedDecisionOverrideDoesNotBypassGate(t *testing.T) {
	buried := fillerWords(299) + ` Reply "yes" if you want me to proceed.`
	for name, outgoing := range map[string]Outgoing{
		"to":  {To: []string{"someone@example.com"}},
		"cc":  {To: []string{"zach@hackclub.com"}, Cc: []string{"someone@example.com"}},
		"bcc": {To: []string{"zach@hackclub.com"}, Bcc: []string{"someone@example.com"}},
	} {
		t.Run(name, func(t *testing.T) {
			service, fake := styleService(t)
			outgoing.Subject, outgoing.Text, outgoing.StyleOverride = "Approval", buried, "needed full breakdown"
			_, err := service.Send(t.Context(), outgoing)
			assertBlocked(t, fake, err)
		})
	}
}
