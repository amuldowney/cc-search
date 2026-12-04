package transcript

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// ExtractRecordEvidence extracts only source locators and recorded parent edges
// from one JSONL record. Malformed input still receives a digest, but cannot
// establish an entry ID or a known parent edge.
func ExtractRecordEvidence(line []byte) RecordEvidence {
	return extractRecordEvidence(line, "")
}

func extractRecordEvidence(line []byte, fallbackPlatform string) RecordEvidence {
	digest := sha256.Sum256(line)
	result := RecordEvidence{RecordSHA256: hex.EncodeToString(digest[:])}

	var rec record
	if err := json.Unmarshal(line, &rec); err != nil {
		return result
	}
	result.RecordType = rec.Type
	top := codexObject(line)
	codex := isCodexRecord(rec)
	nested := map[string]json.RawMessage{}
	if codex {
		raw := rec.Payload
		if len(raw) == 0 {
			raw = rec.Item
		}
		nested = codexObject(codexUnwrapItem(raw))
		result.Platform = "codex"
		switch rec.Type {
		case "session_meta", "turn_context", "compacted", "token_count":
			// These payload IDs identify session/turn metadata, not parentable
			// transcript entries.
		default:
			result.EntryID = codexString(nested, "id", "message_id", "messageId")
			if result.EntryID == "" {
				result.EntryID = rec.ID
			}
		}
	} else {
		switch {
		case rec.Type == "session":
			result.Platform = "pi"
		case rec.UUID != "":
			result.Platform = "claude"
		case rec.Message != nil && rec.Message.Role != "":
			result.Platform = "pi"
		case strings.HasPrefix(rec.CustomType, "pi:") || strings.HasPrefix(rec.CustomType, "pi-remote:"):
			result.Platform = "pi"
		case rec.SessionID != "":
			result.Platform = "claude"
		}
		if result.Platform == "" {
			result.Platform = fallbackPlatform
		}
		if rec.Type != "session" && result.Platform != "" {
			result.EntryID = firstNonEmpty(rec.UUID, rec.ID)
		}
	}

	var parentMaps []map[string]json.RawMessage
	var keys []string
	switch result.Platform {
	case "claude":
		parentMaps, keys = []map[string]json.RawMessage{top}, []string{"parentUuid", "parent_uuid"}
	case "pi":
		parentMaps, keys = []map[string]json.RawMessage{top}, []string{"parentId"}
	case "codex":
		parentMaps = []map[string]json.RawMessage{top}
		if len(nested) > 0 {
			parentMaps = append(parentMaps, nested)
		}
		keys = []string{"parentId", "parent_id", "parentUuid", "parent_uuid"}
	default:
		return result
	}
	for _, obj := range parentMaps {
		for _, key := range keys {
			raw, present := obj[key]
			if !present {
				continue
			}
			result.ParentKnown = true
			if strings.TrimSpace(string(raw)) == "null" {
				return result
			}
			var parent string
			if json.Unmarshal(raw, &parent) == nil {
				result.ParentEntryID = parent
				return result
			}
			// An unrecognized parent value is not evidence of a root.
			result.ParentKnown = false
			return result
		}
	}
	return result
}
