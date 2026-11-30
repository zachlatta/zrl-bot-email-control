package mailbox

import (
	"bytes"
	"encoding/base64"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"regexp"
	"slices"
	"strings"
)

// emDashWarning is returned, never raised, when an agent writes an em dash
// in mail to one of Zach's own addresses (STYLE_CHECKED_RECIPIENTS).
const emDashWarning = "Style: em dash in mail to Zach. Next time use a comma, colon or period."

// emDash matches U+2014 and its HTML entities in any letter case.
var emDash = regexp.MustCompile(`(?i)\x{2014}|&mdash;|&#0*8212;|&#x0*2014;`)

func hasEmDash(value string) bool { return emDash.MatchString(value) }

// styleWarnings checks the agent-written parts of a message (never quoted
// or forwarded history the server added) when To or Cc includes a
// style-checked address. It is advisory only: it does not change what is
// sent and does not touch the recipient gate.
func (s *Service) styleWarnings(to, cc []string, written ...string) []string {
	checked := func(address string) bool {
		return slices.ContainsFunc(s.cfg.StyleChecked, func(v string) bool { return strings.EqualFold(v, address) })
	}
	if !slices.ContainsFunc(slices.Concat(to, cc), checked) {
		return nil
	}
	if slices.ContainsFunc(written, hasEmDash) {
		return []string{emDashWarning}
	}
	return nil
}

// draftStyleWarnings runs styleWarnings on a stored draft. The draft's
// bytes are all there is, so the server-added quote is cut the way it was
// added: the trailing "> " block with its attribution in the text part, and
// everything from the gmail_quote block on in the HTML part. A reply's
// subject is skipped too.
func (s *Service) draftStyleWarnings(raw []byte) []string {
	if len(s.cfg.StyleChecked) == 0 {
		return nil
	}
	message, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return nil
	}
	text, htmlBody := bodyParts(message.Header.Get("Content-Type"), message.Header.Get("Content-Transfer-Encoding"), message.Body)
	text, _ = trimQuoted(text)
	if index := strings.Index(text, forwardedMarker); index >= 0 {
		text = text[:index]
	}
	if index := strings.Index(strings.ToLower(htmlBody), `<div class="gmail_quote"`); index >= 0 {
		htmlBody = htmlBody[:index]
	}
	// A reply's subject is "Re: " plus the original's, which the agent did
	// not write.
	subject := decodeHeader(message.Header.Get("Subject"))
	if message.Header.Get("In-Reply-To") != "" {
		subject = ""
	}
	return s.styleWarnings(addressesOf(message.Header.Get("To")), addressesOf(message.Header.Get("Cc")), subject, text, htmlBody)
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
