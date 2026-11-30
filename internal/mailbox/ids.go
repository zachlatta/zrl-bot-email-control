package mailbox

import (
	"fmt"
	"strings"
)

// idPrefixes are labels agents copy along with an ID from other tools
// ("thread:18c…", "message:18c…"). Gmail IDs never contain a colon.
var idPrefixes = []string{"thread:", "message:"}

// CleanID turns the forms of a Gmail message or thread ID that agents
// actually pass into the bare ID. It strips surrounding space and a leading
// "thread:" or "message:" label. A warehouse-style "account|id" is refused:
// it may name another mailbox, so guessing the ID part would be unsafe.
func CleanID(field, value string) (string, error) {
	id := strings.TrimSpace(value)
	for _, prefix := range idPrefixes {
		if len(id) >= len(prefix) && strings.EqualFold(id[:len(prefix)], prefix) {
			id = strings.TrimSpace(id[len(prefix):])
			break
		}
	}
	if strings.Contains(id, "|") {
		return "", fmt.Errorf("%s %q is not a Gmail ID from this mailbox (it looks like a warehouse account|id); pass the bare Gmail ID from this mailbox's search results (search_messages or search_threads)", field, value)
	}
	return id, nil
}

// cleanIDs applies CleanID to each ID.
func cleanIDs(field string, values []string) ([]string, error) {
	out := make([]string, len(values))
	for i, value := range values {
		id, err := CleanID(field, value)
		if err != nil {
			return nil, err
		}
		out[i] = id
	}
	return out, nil
}
