package mailbox

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"regexp"
	"slices"
	"strings"
)

// Zach's writing rules for mail to his own addresses (STYLE_CHECKED_RECIPIENTS).
// An em dash, a Gmail message id, handing Zach a checkout or form to finish
// because of a bot check, or burying a one-word decision ask deep in a long
// body refuses the send until the agent rewrites it or gives a style_override
// reason. Likely commit hashes, environment variable names and home-directory
// paths can be false positives, so they only warn: the mail is sent. Only what
// the agent wrote is checked, never quoted or forwarded history the server
// added. None of this touches the recipient gate.

// maxStyleExamples caps the examples listed per rule.
const maxStyleExamples = 3

// maxDecisionLeadWords is the maximum number of prose words allowed before the
// first one-word decision ask in mail to Zach.
const maxDecisionLeadWords = 80

// StyleFinding is one rule broken in mail to Zach.
type StyleFinding struct {
	Rule     string   `json:"rule" jsonschema:"em_dash, gmail_message_id, checkpoint_handoff, buried_decision, commit_hash, env_var or home_path."`
	Blocks   bool     `json:"blocks" jsonschema:"True if this refuses a send to Zach (unless style_override is given)."`
	Count    int      `json:"count"`
	Examples []string `json:"examples,omitempty" jsonschema:"Up to 3 matches; for em dashes, the words around each one."`
	Fix      string   `json:"fix" jsonschema:"What to write instead."`
}

type styleRule struct {
	name, label, fix string
	blocks           bool
	// refusal, if set, opens the refusal in place of the generic one.
	refusal string
	// find returns every match in a visible text; an example to show for
	// each comes back alongside.
	find func(string) []string
}

var (
	// emDash matches U+2014 and its HTML entities in any letter case.
	emDash = regexp.MustCompile(`(?i)\x{2014}|&mdash;|&#0*8212;|&#x0*2014;`)
	// hexRun is a whole word of lowercase hex digits.
	hexRun = regexp.MustCompile(`\b[0-9a-f]{7,40}\b`)
	// envVar is an upper-case name with at least one underscore, such as
	// ALLOWED_RECIPIENTS. Every part starts with a letter, so photo names
	// such as PXL_20260101_120000000 do not count.
	envVar = regexp.MustCompile(`\b[A-Z][A-Z0-9]*(?:_[A-Z][A-Z0-9]*)+\b`)
	// link is a URL. Links are for clicking, not reading, so ids, hashes
	// and paths inside one do not count (the bot is asked for full URLs).
	// A host name with a path, such as linkedin.com/in/name, is a link too.
	link = regexp.MustCompile(`(?i)\b(?:[a-z][a-z0-9+.-]*://|mailto:|www\.|(?:[a-z0-9-]+\.)+(?:com|org|net|io|dev|app|co|uk|edu|gov|me|ai)/)[^\s<>"'` + "`" + `]*`)
	// uuid is a UUID, such as a file or run id. Its parts are not commit
	// hashes.
	uuid = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	// homePath is ~/..., /home/<user>, /Users/<user> or $HOME, not inside a
	// word or URL.
	homePath = regexp.MustCompile(`(?:^|[^\w/.:~$-])(~/[^\s"'<>)\]]*|/(?:home|Users)/[\w.-]+[^\s"'<>)\]]*|\$HOME\b[^\s"'<>)\]]*)`)
	// botCheck is a website's anti-bot gate.
	botCheck = regexp.MustCompile(`(?i)\b(?:re|h)?captchas?\b|\bI am human\b|\bverify (?:that )?you(?: are|['’]re) (?:a )?human\b|\bbot[- ]checks?\b|\banti-?bot\b|\bverification checkpoint\b|\bcloudflare (?:\w+ )?challenge\b`)
	// solvedBefore ends the words before a bot check that was got past, as
	// in "solved the CAPTCHA" or "passed the store's bot check".
	solvedBefore = regexp.MustCompile(`(?i)\b(?:solved|passed|cleared|got (?:past|through))\s+(?:[^\s.!?,;:]+\s+){0,2}$`)
	// negated ends text that negates the word after it ("never solved").
	negated = regexp.MustCompile(`(?i)(?:\bnever|\bnot|n['’]t)\s*$`)
	// handoff hands the step back to Zach.
	handoff = regexp.MustCompile(`(?i)\bcomplete\b[^.!?\n]{0,80}\byourself\b|\bfinish (?:it|(?:the|your) \w+) yourself\b|\byou can (?:complete|finish)\b|\bfinish it here\b|\bbuy now directly\b|\bplace (?:the|your) order yourself\b|\bI (?:could not|couldn['’]t|was unable to|was not able to|wasn['’]t able to) (?:finish placing|submit)\b|(?:^|[.!?]\s+)to finish (?:placing|the (?:order|purchase|checkout|booking|form))\b|\byourself to (?:pass|solve|clear|get past)\b`)
	// decisionAsk matches a request for a one-word reply, such as `Reply "yes"`,
	// `reply yes`, `reply "no"`, `answer yes or no`, with straight or curly quotes.
	// Unquoted "no" only matches inside yes/no pairs or before a clear ask boundary
	// (end of text, punctuation, "if" or "to"), so phrases like "reply no later
	// than Friday", "respond no matter what" or "answer no questions" do not fire.
	decisionAsk = regexp.MustCompile(`(?i)\b(?:reply|respond|answer)\s+(?:with\s+)?(?:["'“‘` + "`" + `](?:yes|no|ok|okay|go|approve|approved|confirm|confirmed|proceed)["'”’` + "`" + `]|(?:yes(?:\s*(?:/|or)\s*no)?|no\s*(?:/|or)\s*yes)\b|no(?:$|[.!?,;:]|\s+(?:if|to)\b))`)
)

// unsolvedBotCheck reports whether text mentions a bot check other than as
// one that was got past.
func unsolvedBotCheck(text string) bool {
	for _, match := range botCheck.FindAllStringIndex(text, -1) {
		before := text[max(0, match[0]-60):match[0]]
		solved := solvedBefore.FindStringIndex(before)
		if solved == nil || negated.MatchString(before[:solved[0]]) {
			return true
		}
	}
	return false
}

// isGmailID reports whether a hex word is a Gmail message or thread id: 16
// lowercase hex digits starting with 1, with at least one letter (an
// all-digit number is more likely an order or account number).
func isGmailID(word string) bool {
	return len(word) == 16 && word[0] == '1' && strings.ContainsAny(word, "abcdef")
}

// isCommitHash reports whether a hex word looks like a git hash: letters and
// digits mixed, so plain numbers and words like "deadbeef" do not count.
func isCommitHash(word string) bool {
	return !isGmailID(word) && strings.ContainsAny(word, "abcdef") && strings.ContainsAny(word, "0123456789")
}

// isEnvVar reports whether an UPPER_CASE token looks like an environment
// variable rather than a vendor order code. Any underscore-separated part with
// 5 or more letters and no vowel (A, E, I, O, U, Y) is treated as a code.
func isEnvVar(word string) bool {
	for _, part := range strings.Split(word, "_") {
		letters := 0
		for i := range len(part) {
			if part[i] >= 'A' && part[i] <= 'Z' {
				letters++
			}
		}
		if letters >= 5 && !strings.ContainsAny(part, "AEIOUY") {
			return false
		}
	}
	return true
}

func hexWords(keep func(string) bool) func(string) []string {
	return func(text string) []string {
		var out []string
		for _, word := range hexRun.FindAllString(text, -1) {
			if keep(word) {
				out = append(out, word)
			}
		}
		return out
	}
}

var styleRules = []styleRule{
	{name: "em_dash", label: "em dash", blocks: true,
		fix: "use a comma, colon, period or parentheses instead",
		find: func(text string) []string {
			var out []string
			for _, match := range emDash.FindAllStringIndex(text, -1) {
				out = append(out, excerpt(text, match[0], match[1]))
			}
			return out
		}},
	{name: "gmail_message_id", label: "Gmail message id", blocks: true,
		fix:  "Zach does not read ids; name the message instead (who sent it, the subject, the date)",
		find: hexWords(isGmailID)},
	{name: "checkpoint_handoff", label: "bot-check handoff to Zach", blocks: true,
		refusal: "Not sent: do not hand Zach a checkout or form to finish because of a bot check. Hand that step to a claude/claude-opus-5-5 worker with the openai-computer-use skill and wait for it. If that worker also failed, send again with style_override naming what it tried.",
		fix:     "hand that step to a claude/claude-opus-5-5 worker with the openai-computer-use skill",
		find: func(text string) []string {
			if !unsolvedBotCheck(text) {
				return nil
			}
			var out []string
			for _, match := range handoff.FindAllStringIndex(text, -1) {
				out = append(out, excerpt(text, match[0], match[1]))
			}
			return out
		}},
	{name: "buried_decision", label: "buried decision ask", blocks: true,
		refusal: "Not sent: do not bury a decision ask deep in a long email to Zach. Put the decision first: recommendation, the one-word answer you need and the cost, in under 60 words; detail can follow. Only if this layout is genuinely needed, send again with style_override set to the reason.",
		fix:     "Put the decision first: recommendation, the one-word answer you need and the cost, in under 60 words; detail can follow.",
		find: func(text string) []string {
			match := decisionAsk.FindStringIndex(text)
			if match == nil || len(strings.Fields(text[:match[0]])) < maxDecisionLeadWords {
				return nil
			}
			return []string{excerpt(text, match[0], match[1])}
		}},
	{name: "commit_hash", label: "likely commit hash or hex id",
		fix:  "say in words what changed or what it is",
		find: hexWords(isCommitHash)},
	{name: "env_var", label: "environment variable name",
		fix: "say what the setting does instead",
		find: func(text string) []string {
			var out []string
			for _, word := range envVar.FindAllString(text, -1) {
				if isEnvVar(word) {
					out = append(out, word)
				}
			}
			return out
		}},
	{name: "home_path", label: "home-directory path",
		fix: "say what the file is, or link to it, instead",
		find: func(text string) []string {
			var out []string
			for _, match := range homePath.FindAllStringSubmatch(text, -1) {
				out = append(out, strings.TrimRight(match[1], ".,;:!?"))
			}
			return out
		}},
}

// excerpt returns the words around text[start:end] on one line.
func excerpt(text string, start, end int) string {
	before, after := []rune(text[:start]), []rune(text[end:])
	const width = 15
	if len(before) > width {
		before = before[len(before)-width:]
	}
	if len(after) > width {
		after = after[:width]
	}
	return strings.Join(strings.Fields(string(before)+text[start:end]+string(after)), " ")
}

// scanStyle checks plain-text parts as written and HTML parts as Zach sees
// them: em dash entities in any case count, tags and attributes do not.
func scanStyle(plain, htmlParts []string) []StyleFinding {
	visible := slices.Clone(plain)
	for _, part := range htmlParts {
		visible = append(visible, htmlToText(emDash.ReplaceAllString(part, "—")))
	}
	// Every rule but the em dash reads prose only: links and UUIDs out.
	prose := make([]string, len(visible))
	for i, text := range visible {
		prose[i] = uuid.ReplaceAllString(link.ReplaceAllString(text, " "), " ")
	}
	var findings []StyleFinding
	for _, rule := range styleRules {
		texts := prose
		if rule.name == "em_dash" {
			texts = visible
		}
		finding := StyleFinding{Rule: rule.name, Blocks: rule.blocks, Fix: rule.fix}
		// The text and HTML parts are usually the same words, so the count
		// is the larger of the two, not their sum.
		var plainCount, htmlCount int
		for i, text := range texts {
			for _, example := range rule.find(text) {
				if i < len(plain) {
					plainCount++
				} else {
					htmlCount++
				}
				if len(finding.Examples) < maxStyleExamples && !slices.Contains(finding.Examples, example) {
					finding.Examples = append(finding.Examples, example)
				}
			}
		}
		finding.Count = max(plainCount, htmlCount)
		if finding.Count > 0 {
			findings = append(findings, finding)
		}
	}
	return findings
}

func ruleOf(name string) styleRule {
	for _, rule := range styleRules {
		if rule.name == name {
			return rule
		}
	}
	return styleRule{name: name, label: name}
}

func ruleLabel(name string) string { return ruleOf(name).label }

func describeFinding(finding StyleFinding) string {
	line := fmt.Sprintf("%s (%d): %s.", ruleLabel(finding.Rule), finding.Count, strings.TrimSuffix(finding.Fix, "."))
	if len(finding.Examples) > 0 {
		quoted := make([]string, len(finding.Examples))
		for i, example := range finding.Examples {
			quoted[i] = fmt.Sprintf("%q", example)
		}
		line += " Found: " + strings.Join(quoted, ", ")
	}
	return line
}

// StyleError refuses a send to Zach that breaks his writing rules. Nothing
// was sent; the agent rewrites and sends again.
type StyleError struct {
	Findings []StyleFinding
}

func (e *StyleError) Error() string { return refusalMessage(e.Findings) }

func refusalMessage(findings []StyleFinding) string {
	var message strings.Builder
	generic := false
	for _, finding := range findings {
		if refusal := ruleOf(finding.Rule).refusal; finding.Blocks && refusal != "" {
			message.WriteString(refusal + "\n")
		} else if finding.Blocks {
			generic = true
		}
	}
	if generic {
		lead := "Not sent: mail"
		if message.Len() > 0 {
			lead = "Also, mail"
		}
		message.WriteString(lead + " to Zach must not contain an em dash or a Gmail message id. ")
	}
	message.WriteString("Rewrite these and send again:")
	for _, finding := range findings {
		if finding.Blocks {
			message.WriteString("\n- " + describeFinding(finding))
		}
	}
	if slices.ContainsFunc(findings, func(f StyleFinding) bool { return !f.Blocks }) {
		message.WriteString("\nAlso rewrite these unless Zach needs them (on their own they do not block):")
		for _, finding := range findings {
			if !finding.Blocks {
				message.WriteString("\n- " + describeFinding(finding))
			}
		}
	}
	message.WriteString("\nCall check_style to check a rewrite without sending.")
	if generic {
		message.WriteString(" Only if Zach asked for this (for example he asked for the message ids), send again with style_override set to the reason.")
	}
	return message.String()
}

// styleWarning describes a finding in a mail that was sent.
func styleWarning(finding StyleFinding, override string) string {
	examples := ""
	if len(finding.Examples) > 0 && finding.Rule != "em_dash" {
		examples = " (" + strings.Join(finding.Examples, ", ") + ")"
	}
	if finding.Blocks {
		return fmt.Sprintf("Style: %s in mail to Zach%s, sent because of style_override %q.", ruleLabel(finding.Rule), examples, override)
	}
	return fmt.Sprintf("Style: %s in mail to Zach%s. Sent anyway; do not resend. Unless Zach needs it, %s.", ruleLabel(finding.Rule), examples, finding.Fix)
}

// styleChecked reports whether To or Cc includes one of Zach's addresses.
// Bcc does not count.
func (s *Service) styleChecked(to, cc []string) bool {
	return slices.ContainsFunc(slices.Concat(to, cc), func(address string) bool {
		return slices.ContainsFunc(s.cfg.StyleChecked, func(v string) bool { return strings.EqualFold(v, address) })
	})
}

// checkStyle runs Zach's writing rules on what the agent wrote when To or
// Cc includes one of his addresses. It returns a *StyleError when the mail
// must not be sent, and otherwise the warnings to return with the result.
func (s *Service) checkStyle(to, cc []string, override string, plain, htmlParts []string) ([]string, error) {
	if !s.styleChecked(to, cc) {
		return nil, nil
	}
	findings := scanStyle(plain, htmlParts)
	override = strings.TrimSpace(override)
	if override == "" && slices.ContainsFunc(findings, func(f StyleFinding) bool { return f.Blocks }) {
		return nil, &StyleError{Findings: findings}
	}
	var warnings []string
	for _, finding := range findings {
		warnings = append(warnings, styleWarning(finding, override))
	}
	return warnings, nil
}

// draftWritten reads a stored draft's recipients and the parts the agent
// wrote. The draft's bytes are all there is, so the server-added quote is
// cut the way it was added: the trailing "> " block with its attribution in
// the text part, and everything from the gmail_quote block on in the HTML
// part. A reply's subject ("Re: " plus the original's) is skipped too.
func draftWritten(raw []byte) (to, cc, plain, htmlParts []string, err error) {
	message, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("read draft: %w", err)
	}
	text, htmlBody := bodyParts(message.Header.Get("Content-Type"), message.Header.Get("Content-Transfer-Encoding"), message.Body)
	text, _ = trimQuoted(text)
	if index := strings.Index(text, forwardedMarker); index >= 0 {
		text = text[:index]
	}
	if index := strings.Index(strings.ToLower(htmlBody), `<div class="gmail_quote"`); index >= 0 {
		htmlBody = htmlBody[:index]
	}
	subject := decodeHeader(message.Header.Get("Subject"))
	if message.Header.Get("In-Reply-To") != "" {
		subject = ""
	}
	return addressesOf(message.Header.Get("To")), addressesOf(message.Header.Get("Cc")), []string{subject, text}, []string{htmlBody}, nil
}

// draftStyle runs checkStyle on a stored draft.
func (s *Service) draftStyle(raw []byte, override string) ([]string, error) {
	if len(s.cfg.StyleChecked) == 0 {
		return nil, nil
	}
	to, cc, plain, htmlParts, err := draftWritten(raw)
	if err != nil {
		// The gate reads the same bytes and refuses what it cannot parse.
		return nil, nil
	}
	return s.checkStyle(to, cc, override, plain, htmlParts)
}

// CheckStyleInput is a message to check against Zach's writing rules
// without sending it.
type CheckStyleInput struct {
	To      []string `json:"to,omitempty" jsonschema:"Recipients you will send to. Omit to check as mail to Zach (for example a reply to him)."`
	Cc      []string `json:"cc,omitempty"`
	Subject string   `json:"subject,omitempty"`
	Text    string   `json:"text,omitempty" jsonschema:"Plain-text body, or the note of a reply or forward."`
	HTML    string   `json:"html,omitempty"`
	DraftID string   `json:"draft_id,omitempty" jsonschema:"Check a stored draft exactly as send_draft would, instead of to/cc/subject/text/html."`
}

// StyleReport is what check_style found.
type StyleReport struct {
	AppliesToZach bool           `json:"applies_to_zach" jsonschema:"The mail goes to Zach (To or Cc), so the rules apply when it is sent."`
	WouldRefuse   bool           `json:"would_refuse" jsonschema:"Sending this as is would be refused."`
	Findings      []StyleFinding `json:"findings,omitempty"`
	Message       string         `json:"message"`
}

// CheckStyle returns the findings a send of input would get, without
// sending anything.
func (s *Service) CheckStyle(ctx context.Context, input CheckStyleInput) (StyleReport, error) {
	to, cc := input.To, input.Cc
	plain, htmlParts := []string{input.Subject, input.Text}, []string{input.HTML}
	if input.DraftID != "" {
		if len(to)+len(cc) > 0 || input.Subject != "" || input.Text != "" || input.HTML != "" {
			return StyleReport{}, errors.New("give either draft_id or to/cc/subject/text/html, not both")
		}
		service, err := s.gmail(ctx)
		if err != nil {
			return StyleReport{}, err
		}
		raw, _, err := rawDraft(ctx, service, input.DraftID)
		if err != nil {
			return StyleReport{}, err
		}
		if to, cc, plain, htmlParts, err = draftWritten(raw); err != nil {
			return StyleReport{}, err
		}
	}
	report := StyleReport{Findings: scanStyle(plain, htmlParts)}
	report.AppliesToZach = len(s.cfg.StyleChecked) > 0 && (len(to)+len(cc) == 0 || s.styleChecked(to, cc))
	report.WouldRefuse = report.AppliesToZach && slices.ContainsFunc(report.Findings, func(f StyleFinding) bool { return f.Blocks })
	switch {
	case report.WouldRefuse:
		report.Message = refusalMessage(report.Findings)
	case len(report.Findings) == 0:
		report.Message = "No style problems found."
	case !report.AppliesToZach:
		report.Message = "Not mail to Zach, so nothing here blocks or warns when sent. Found: " + describeAll(report.Findings)
	default:
		report.Message = "Would be sent with warnings. Unless Zach needs them, rewrite: " + describeAll(report.Findings)
	}
	return report, nil
}

func describeAll(findings []StyleFinding) string {
	lines := make([]string, len(findings))
	for i, finding := range findings {
		lines[i] = describeFinding(finding)
	}
	return strings.Join(lines, " ")
}

// bodyParts returns the first text/plain and text/html bodies that are not
// attachments.
func bodyParts(contentType, encoding string, body io.Reader) (text, htmlBody string) {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		mediaType = "text/plain"
	}
	if strings.HasPrefix(mediaType, "multipart/") {
		reader := multipart.NewReader(body, params["boundary"])
		for {
			part, err := reader.NextPart()
			if err != nil {
				return text, htmlBody
			}
			if disposition, _, _ := mime.ParseMediaType(part.Header.Get("Content-Disposition")); disposition == "attachment" {
				continue
			}
			partText, partHTML := bodyParts(part.Header.Get("Content-Type"), part.Header.Get("Content-Transfer-Encoding"), part)
			if text == "" {
				text = partText
			}
			if htmlBody == "" {
				htmlBody = partHTML
			}
		}
	}
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "quoted-printable":
		body = quotedprintable.NewReader(body)
	case "base64":
		body = base64.NewDecoder(base64.StdEncoding, body)
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return "", ""
	}
	switch mediaType {
	case "text/plain":
		return strings.ReplaceAll(string(data), "\r\n", "\n"), ""
	case "text/html":
		return "", string(data)
	}
	return "", ""
}
