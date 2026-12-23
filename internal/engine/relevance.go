package engine

import (
	"sort"
	"strings"
	"unicode"
)

const maxQueryRunes = 256

// NormalizeQuery folds full-width ASCII to half-width, collapses full-width /
// zero-width spaces and repeated whitespace so TCP/KAD tokenization sees a
// stable query.
func NormalizeQuery(s string) string {
	s = strings.Map(func(r rune) rune {
		switch r {
		case '\u3000', '\u00a0', '\u200b', '\u200c', '\u200d', '\ufeff', '\u202f', '\u205f':
			return ' '
		}
		if r >= 0x2000 && r <= 0x200a {
			return ' '
		}
		if r >= 0xff01 && r <= 0xff5e {
			return r - 0xfee0
		}
		return r
	}, s)
	return strings.Join(strings.Fields(s), " ")
}

func queryTokens(query string) []string {
	fields := strings.FieldsFunc(query, func(r rune) bool {
		switch r {
		case ',', ';', '，', '、', '；', '|', '｜', '/', '\\', '\t', '\r', '\n',
			'"', '\'', '(', ')', '（', '）', '[', ']', '{', '}':
			return true
		}
		return unicode.IsSpace(r)
	})
	out := make([]string, 0, len(fields))
	seen := make(map[string]struct{}, len(fields))
	for _, f := range fields {
		t := normalizeForMatch(f)
		if t == "" {
			continue
		}
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	if len(out) == 0 {
		if t := normalizeForMatch(query); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func normalizeForMatch(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func stripFileExtension(name string) string {
	i := strings.LastIndex(name, ".")
	if i <= 0 || i >= len(name)-1 {
		return name
	}
	ext := name[i+1:]
	if len(ext) > 8 || strings.ContainsAny(ext, " /\\") {
		return name
	}
	for _, r := range ext {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return name
		}
	}
	return name[:i]
}

// relevanceTier scores how well a filename matches the query:
// 0 exact name, 1 phrase/prefix, 2 all tokens, 3 some tokens, 4 none.
func relevanceTier(filename, query string, tokens []string) (tier, matched int) {
	nf := normalizeForMatch(filename)
	if nf == "" || len(tokens) == 0 {
		return 4, 0
	}
	nq := normalizeForMatch(query)
	base := normalizeForMatch(stripFileExtension(filename))
	if nq != "" && (nf == nq || base == nq) {
		return 0, len(tokens)
	}
	if nq != "" && (strings.HasPrefix(nf, nq) || strings.HasPrefix(base, nq) ||
		strings.Contains(base, nq) || strings.Contains(nf, nq)) {
		return 1, len(tokens)
	}
	for _, t := range tokens {
		if strings.Contains(nf, t) {
			matched++
		}
	}
	if matched == len(tokens) {
		return 2, matched
	}
	if matched > 0 {
		return 3, matched
	}
	return 4, 0
}

// rankResults puts more relevant filename matches first while preserving the
// backend order (sources/complete/size) inside the same relevance tier.
func rankResults(query string, results []Result) []Result {
	tokens := queryTokens(query)
	if len(tokens) == 0 || len(results) < 2 {
		return results
	}
	type scored struct {
		r       Result
		tier    int
		matched int
		idx     int
	}
	list := make([]scored, len(results))
	for i, r := range results {
		tier, matched := relevanceTier(r.FileName, query, tokens)
		list[i] = scored{r: r, tier: tier, matched: matched, idx: i}
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].tier != list[j].tier {
			return list[i].tier < list[j].tier
		}
		if list[i].matched != list[j].matched {
			return list[i].matched > list[j].matched
		}
		return list[i].idx < list[j].idx
	})
	out := make([]Result, len(list))
	for i := range list {
		out[i] = list[i].r
	}
	return out
}

// filterStrict keeps only hits whose filename contains every query token.
// When nothing matches at all it falls back to the unfiltered list so a
// punctuation-heavy or noisy query still returns results.
func filterStrict(query string, results []Result) []Result {
	tokens := queryTokens(query)
	if len(tokens) == 0 || len(results) == 0 {
		return results
	}
	out := make([]Result, 0, len(results))
	for _, r := range results {
		nf := normalizeForMatch(r.FileName)
		all := true
		for _, t := range tokens {
			if !strings.Contains(nf, t) {
				all = false
				break
			}
		}
		if all {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return results
	}
	return out
}
