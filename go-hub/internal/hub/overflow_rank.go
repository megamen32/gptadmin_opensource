package hub

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const overflowRankBytes = 2 << 20

var russianWord = regexp.MustCompile(`[А-Яа-яЁё]+`)
var overflowDiagnostic = regexp.MustCompile(`(?i)error|fail|panic|exception|warn|denied|timeout`)

func russianStem(word string) string {
	word = strings.ReplaceAll(strings.ToLower(word), "ё", "е")
	for _, ending := range []string{"иями", "ами", "ями", "ого", "его", "ому", "ему", "ах", "ях", "ов", "ев", "ам", "ям", "ой", "ей", "ом", "ем", "ы", "и", "а", "я", "е", "у", "ю", "о"} {
		if stem, ok := strings.CutSuffix(word, ending); ok && utf8.RuneCountInString(stem) >= 4 {
			return stem
		}
	}
	return word
}

func overflowMatch(query string) string {
	var terms []string
	seen := map[string]bool{}
	for word := range strings.FieldsFuncSeq(query, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if len(word) > 128 {
			continue
		}
		word = russianWord.ReplaceAllStringFunc(strings.ToLower(word), russianStem)
		switch word {
		case "a", "an", "and", "or", "the", "of", "to", "in", "и", "в", "во", "на", "из", "за", "с", "по", "для", "не":
			continue
		}
		if !seen[word] {
			terms = append(terms, `"`+word+`"*`)
			seen[word] = true
		}
		if len(terms) == 32 {
			break
		}
	}
	return strings.Join(terms, " OR ")
}

type overflowChunk struct {
	ID    int     `json:"chunk_id"`
	Start int     `json:"line_start"`
	End   int     `json:"line_end"`
	Score float64 `json:"score"`
	Text  string  `json:"text"`
	focus int
}

// Rank in a transaction-local index. A preview must not promote an automatic
// source into a retained, permanently indexed source.
func (s *ContentStore) overflowChunks(principal string, source ContentSource, query string) ([]overflowChunk, string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, "", err
	}
	defer tx.Rollback()
	match := overflowMatch(query)
	if match != "" {
		if _, err = tx.Exec(`CREATE VIRTUAL TABLE temp.overflow_fts USING fts5(body, tokenize='unicode61 remove_diacritics 2')`); err != nil {
			return nil, "", err
		}
	}
	rows, err := tx.Query(`SELECT c.chunk_id,c.line_start,c.line_end,c.body FROM content_chunks c JOIN content_sources x ON x.id=c.source_id AND x.principal=c.principal WHERE c.principal=? AND c.source_id=? AND x.expires>? ORDER BY c.chunk_id`, principal, source.ID, time.Now().Unix())
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var chunks []overflowChunk
	remaining := overflowRankBytes
	for remaining > 0 && rows.Next() {
		var c overflowChunk
		if err = rows.Scan(&c.ID, &c.Start, &c.End, &c.Text); err != nil {
			return nil, "", err
		}
		if len(c.Text) > remaining {
			c.Text = utf8Prefix([]byte(c.Text), remaining)
			c.End = c.Start + strings.Count(strings.TrimSuffix(c.Text, "\n"), "\n")
			remaining = 0
		} else {
			remaining -= len(c.Text)
		}
		chunks = append(chunks, c)
		if match != "" {
			// Preserve byte offsets so SQLite's first highlighted match points
			// into the original UTF-8 text, including inflected word endings.
			body := russianWord.ReplaceAllStringFunc(c.Text, func(word string) string {
				stem := russianStem(word)
				return stem + strings.Repeat(" ", len(word)-len(stem))
			})
			body = strings.ReplaceAll(body, "\x01", " ")
			if _, err = tx.Exec("INSERT INTO overflow_fts(rowid,body) VALUES(?,?)", len(chunks), body); err != nil {
				return nil, "", err
			}
		}
	}
	if err = rows.Err(); err != nil {
		return nil, "", err
	}
	rows.Close()
	var hits []overflowChunk
	if match != "" {
		ranked, err := tx.Query(`SELECT rowid,bm25(overflow_fts),highlight(overflow_fts,0,char(1),char(2)) FROM overflow_fts WHERE overflow_fts MATCH ? ORDER BY bm25(overflow_fts),rowid LIMIT 5`, match)
		if err != nil {
			return nil, "", err
		}
		defer ranked.Close()
		for ranked.Next() {
			var n int
			var score float64
			var marked string
			if err = ranked.Scan(&n, &score, &marked); err != nil {
				return nil, "", err
			}
			c := chunks[n-1]
			c.Score, c.focus = score, strings.IndexByte(marked, 1)
			hits = append(hits, c)
		}
		if err = ranked.Err(); err != nil {
			return nil, "", err
		}
		if len(hits) > 0 {
			return hits, "bm25", nil
		}
	}
	if len(chunks) > 0 {
		hits = append(hits, chunks[0])
		if len(chunks) > 1 {
			tail := chunks[len(chunks)-1]
			tail.focus = len(tail.Text)
			hits = append(hits, tail)
		}
		for i, c := range chunks {
			loc := overflowDiagnostic.FindStringIndex(c.Text)
			if loc == nil {
				continue
			}
			switch i {
			case 0:
				hits[0].focus = loc[0]
			case len(chunks) - 1:
				hits[1].focus = loc[0]
			default:
				if len(hits) < 5 {
					c.focus = loc[0]
					hits = append(hits, c)
				}
			}
		}
	}
	return hits, "fallback", nil
}

func overflowExcerpt(c overflowChunk, size int) string {
	size = min(size, len(c.Text))
	start := max(0, min(c.focus-size/2, len(c.Text)-size))
	for start < len(c.Text) && !utf8.RuneStart(c.Text[start]) {
		start++
	}
	return utf8Prefix([]byte(c.Text[start:]), size)
}

func (s *ContentStore) addOverflowPreview(principal string, source ContentSource, query string, descriptor map[string]any, maxOut, logBytes int) {
	base, _ := json.Marshal(descriptor)
	if len(base)+logBytes+100 >= maxOut {
		return
	}
	hits, by, err := s.overflowChunks(principal, source, query)
	if err != nil || len(hits) == 0 {
		return
	}
	descriptor["ranked_by"] = by
	if source.Bytes > overflowRankBytes {
		descriptor["ranked_scope"] = "first_2097152_bytes"
	}
	descriptor["top_chunks"] = []overflowChunk{}
	empty, _ := json.Marshal(descriptor)
	budget := min(maxOut*6/10-2, maxOut-logBytes-len(empty))
	preview := []overflowChunk{}
	for i, c := range hits {
		// Share the remaining wire budget, accounting for JSON escaping.
		metadata := c
		metadata.Text = ""
		overhead, _ := json.Marshal(metadata)
		allowance := min(budget, max(len(overhead)+32, budget/(len(hits)-i)))
		for size := 600; size >= 1; size /= 2 {
			hit := c
			hit.Text = overflowExcerpt(c, size)
			raw, _ := json.Marshal(hit)
			cost := len(raw) + 1
			if cost <= allowance && (hit.Text != "" || c.Text == "") {
				preview = append(preview, hit)
				budget -= cost
				break
			}
		}
		if len(preview) <= i {
			break
		}
	}
	if len(preview) == 0 {
		delete(descriptor, "top_chunks")
		delete(descriptor, "ranked_by")
		delete(descriptor, "ranked_scope")
		return
	}
	descriptor["top_chunks"] = preview
}
