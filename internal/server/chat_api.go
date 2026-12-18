package server

import (
	"net/http"
	"sort"
	"strconv"
	"strings"

	"webllm-local-agent/internal/protocol"
)

const (
	defaultChatSearchLimit = 50
	maxChatSearchLimit     = 100
	maxChatSearchExcerpt   = 160
)

func (s *Server) handleChatSearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "use GET")
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeOK(w, protocol.ChatSearchResponse{Query: "", Total: 0, Results: []protocol.ChatSearchHit{}})
		return
	}
	limit := defaultChatSearchLimit
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > maxChatSearchLimit {
		limit = maxChatSearchLimit
	}
	roomFilter := strings.TrimSpace(r.URL.Query().Get("room"))
	actorFilter := strings.TrimSpace(r.URL.Query().Get("actor"))

	hits := s.searchDirectHits(q)
	if roomFilter != "" || actorFilter != "" {
		filtered := hits[:0]
		for _, h := range hits {
			if roomFilter != "" && !strings.EqualFold(h.Room, roomFilter) {
				continue
			}
			if actorFilter != "" && !strings.EqualFold(h.Actor, actorFilter) {
				continue
			}
			filtered = append(filtered, h)
		}
		hits = filtered
	}
	sort.Slice(hits, func(i, j int) bool {
		return hits[i].Timestamp > hits[j].Timestamp
	})
	total := len(hits)
	if len(hits) > limit {
		hits = hits[:limit]
	}
	if hits == nil {
		hits = []protocol.ChatSearchHit{}
	}
	writeOK(w, protocol.ChatSearchResponse{
		Query:   q,
		Total:   total,
		Results: hits,
	})
}

func (s *Server) searchDirectHits(query string) []protocol.ChatSearchHit {
	if s.direct == nil {
		return nil
	}
	var hits []protocol.ChatSearchHit
	if sqlRows, ok := s.direct.SearchDirectMessages(query, 0); ok {
		for _, row := range sqlRows {
			if row.Message.Retracted {
				continue
			}
			excerpt, matched := matchSearchExcerpt(row.Message.Content, query, maxChatSearchExcerpt)
			if !matched {
				continue
			}
			hits = append(hits, protocol.ChatSearchHit{
				Scope:     "direct",
				Room:      row.Session.Room,
				RoomTitle: row.Session.RoomTitle,
				Actor:     row.Session.Actor,
				Sender:    directHitSender(row.Message.Role, row.Session.Actor),
				Backend:   nonEmptyStr(row.Message.Backend, row.Session.Backend),
				MessageID: row.Message.ID,
				Seq:       uint64(row.Message.Seq),
				Excerpt:   excerpt,
				Timestamp: nonEmptyStr(row.Message.Timestamp, row.Session.UpdatedAt),
			})
		}
	} else {
		for _, th := range s.direct.SnapshotAllThreads() {
			for _, msg := range th.Messages {
				if msg.Retracted {
					continue
				}
				excerpt, matched := matchSearchExcerpt(msg.Content, query, maxChatSearchExcerpt)
				if !matched {
					continue
				}
				hits = append(hits, protocol.ChatSearchHit{
					Scope:     "direct",
					Room:      th.Session.Room,
					RoomTitle: th.Session.RoomTitle,
					Actor:     th.Session.Actor,
					Sender:    directHitSender(msg.Role, th.Session.Actor),
					Backend:   nonEmptyStr(msg.Backend, th.Session.Backend),
					MessageID: msg.ID,
					Seq:       uint64(msg.Seq),
					Excerpt:   excerpt,
					Timestamp: nonEmptyStr(msg.Timestamp, th.Session.UpdatedAt),
				})
			}
		}
	}

	if archRecs, ok := s.direct.SearchDirectArchives(query); ok {
		for _, rec := range archRecs {
			for _, msg := range rec.Messages {
				if msg.Retracted {
					continue
				}
				excerpt, matched := matchSearchExcerpt(msg.Content, query, maxChatSearchExcerpt)
				if !matched {
					continue
				}
				hits = append(hits, protocol.ChatSearchHit{
					Scope:     "direct_archive",
					Room:      rec.Entry.Room,
					RoomTitle: rec.Entry.ProjectLabel,
					Actor:     rec.Entry.Actor,
					Sender:    directHitSender(msg.Role, rec.Entry.Actor),
					Backend:   nonEmptyStr(msg.Backend, rec.Entry.Backend),
					ArchiveID: rec.Entry.ID,
					MessageID: msg.ID,
					Seq:       uint64(msg.Seq),
					Excerpt:   excerpt,
					Timestamp: nonEmptyStr(msg.Timestamp, rec.Entry.ArchivedAt),
				})
			}
		}
	}
	return hits
}

func directHitSender(role, actor string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "user":
		return "user"
	case "system":
		return "system"
	default:
		return nonEmptyStr(actor, "assistant")
	}
}

func matchSearchExcerpt(text, query string, maxRunes int) (string, bool) {
	lowText := strings.ToLower(text)
	lowQ := strings.ToLower(strings.TrimSpace(query))
	if lowQ == "" {
		return "", false
	}
	idx := strings.Index(lowText, lowQ)
	if idx < 0 {
		return "", false
	}
	runes := []rune(strings.ReplaceAll(strings.TrimSpace(text), "\n", " "))
	if len(runes) <= maxRunes {
		return string(runes), true
	}
	prefixRunes := len([]rune(text[:idx]))
	start := prefixRunes - maxRunes/3
	if start < 0 {
		start = 0
	}
	end := start + maxRunes
	if end > len(runes) {
		end = len(runes)
		start = max(0, end-maxRunes)
	}
	out := string(runes[start:end])
	if start > 0 {
		out = "…" + out
	}
	if end < len(runes) {
		out = out + "…"
	}
	return out, true
}
