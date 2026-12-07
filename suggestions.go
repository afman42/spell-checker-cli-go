package main

import (
	"bytes"
	"encoding/gob"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

// BKNode is a node in the BK-tree. The fields are exported so a built tree can
// be persisted with encoding/gob for cross-run caching.
type BKNode struct {
	Word     string
	Children map[int]*BKNode
}

// GobEncode writes the node in the default gob layout (word + children).
// It exists so GobDecode can count nodes during decode; the encoding is
// unchanged, so caches written by either version decode identically.
func (n *BKNode) GobEncode() ([]byte, error) {
	var buf bytes.Buffer
	enc := gob.NewEncoder(&buf)
	if err := enc.Encode(n.Word); err != nil {
		return nil, err
	}
	if err := enc.Encode(n.Children); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// GobDecode reads one node and counts it against the decode budget in
// tree_cache.go. A gob stream can expand a few input bytes into many nodes,
// so counting during decode — not a post-decode check on the root's
// children (keyed by distance, at most ~200) — is what bounds allocation.
func (n *BKNode) GobDecode(data []byte) error {
	bkDecodeMu.Lock()
	bkDecodeCount++
	over := bkDecodeCount > maxTreeCacheNodes
	bkDecodeMu.Unlock()
	if over {
		return ErrImplausibleTreeCacheStructure
	}
	dec := gob.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&n.Word); err != nil {
		return err
	}
	return dec.Decode(&n.Children)
}

// BKTree implements a Burkhard-Keller tree for efficient fuzzy string matching.
// A tree must not be modified after publication to concurrent readers:
// concurrent Search is safe only on a frozen tree (use via ConcurrentDictionary).
type BKTree struct {
	Root *BKNode
}

// scoredWord pairs a candidate suggestion with its edit distance.
type scoredWord struct {
	word     string
	distance int
}

// NewBKTree creates a new BK-tree from a dictionary
func NewBKTree(dictionary map[string]struct{}) *BKTree {
	tree := &BKTree{}
	for word := range dictionary {
		tree.Add(word)
	}
	return tree
}

// Add inserts a word into the BK-tree
func (tree *BKTree) Add(word string) {
	if tree.Root == nil {
		tree.Root = &BKNode{Word: word, Children: make(map[int]*BKNode)}
		return
	}

	node := tree.Root
	for {
		distance := levenshteinDistance(node.Word, word)
		if distance == 0 {
			// Word already exists
			return
		}

		if child, exists := node.Children[distance]; exists {
			node = child
		} else {
			node.Children[distance] = &BKNode{Word: word, Children: make(map[int]*BKNode)}
			return
		}
	}
}

// Search finds words within a given edit distance threshold, paired with distance.
func (tree *BKTree) Search(word string, threshold int) []scoredWord {
	if tree.Root == nil {
		return []scoredWord{}
	}
	results := []scoredWord{}
	tree.searchRecursive(tree.Root, word, threshold, &results)
	return results
}

// searchRecursive is the helper for searching the BK-tree
func (tree *BKTree) searchRecursive(node *BKNode, word string, threshold int, results *[]scoredWord) {
	distance := levenshteinDistance(node.Word, word)

	if distance <= threshold {
		*results = append(*results, scoredWord{word: node.Word, distance: distance})
	}

	// Check subtrees that could contain matches: distances [distance-threshold, distance+threshold]
	for i := distance - threshold; i <= distance+threshold; i++ {
		if i >= 0 {
			if child, exists := node.Children[i]; exists {
				tree.searchRecursive(child, word, threshold, results)
			}
		}
	}
}

// levenshteinThreshold is the maximum edit distance to be considered a suggestion.
const levenshteinThreshold = 2

// maxSuggestions caps how many suggestions are returned for a single typo.
const maxSuggestions = 5

// maxSuggestionWordLength caps words fed into Levenshtein to prevent OOM
// from pathological input (e.g. binary data misidentified as text).
const maxSuggestionWordLength = 200

// rankedWord is a suggestion with its transposition-aware score and a flag for
// whether it is an exact adjacent-transposition match (teh→the).
type rankedWord struct {
	word  string
	eff   int
	trans bool
	adj   bool
}

// rankSuggestions sorts candidates by edit distance (closest first), then by
// how closely they match the typo's structure — transposition matches first,
// then whether the typo's letters still appear in order in the suggestion,
// then their shared prefix length — so a naive alphabetical tie-break can't
// shove "whorl" ahead of "world" for the typo "worl". Distances account for
// transpositions (teh→the), which plain Levenshtein counts as 2 edits.
// Returns at most maxSuggestions words.
func rankSuggestions(scored []scoredWord, typo string) []string {
	typoLower := strings.ToLower(typo)

	byEff := make([]rankedWord, len(scored))
	for i, s := range scored {
		osa := osaDistance(typoLower, s.word)
		eff := s.distance
		if osa < eff {
			eff = osa
		}
		byEff[i] = rankedWord{
			word:  s.word,
			eff:   eff,
			trans: osa < s.distance,
			adj:   keyboardAdjacent(typoLower, s.word),
		}
	}

	sort.Slice(byEff, func(i, j int) bool {
		a, b := byEff[i], byEff[j]
		if a.eff != b.eff {
			return a.eff < b.eff
		}
		if a.trans != b.trans {
			return a.trans
		}
		aSub, bSub := isSubsequence(typoLower, a.word), isSubsequence(typoLower, b.word)
		if aSub != bSub {
			return aSub
		}
		aPre, bPre := commonPrefixLen(typoLower, a.word), commonPrefixLen(typoLower, b.word)
		if aPre != bPre {
			return aPre > bPre
		}
		// Around identical distance/prefix candidates, prefer the one that
		// differs from the typo by a single QWERTY-adjacent keypress (e.g.
		// "mork" -> "mirk": o and i are adjacent on the home rows). This only
		// fires when one candidate is literally a fat-finger slip of the other;
		// "lazi" -> "laze" vs "lazy" is NOT decided here (i is not adjacent to
		// e or y), so that pair stays alphabetical.
		if a.adj != b.adj {
			return a.adj
		}
		return a.word < b.word
	})
	limit := len(byEff)
	if limit > maxSuggestions {
		limit = maxSuggestions
	}
	out := make([]string, 0, limit)
	for i := 0; i < limit; i++ {
		out = append(out, byEff[i].word)
	}
	return out
}

// osaDistance is the optimal string alignment distance (a.k.a. Damerau-
// Levenshtein), which treats an adjacent transposition as one edit. It is only
// used to score and rank candidates already found by the BK-tree search, so the
// tree's metric properties are unaffected.
func osaDistance(aStr, bStr string) int {
	if len(aStr) > maxSuggestionWordLength || len(bStr) > maxSuggestionWordLength {
		if len(aStr) > len(bStr) {
			return len(aStr)
		}
		return len(bStr)
	}
	a := []rune(aStr)
	b := []rune(bStr)
	lenA, lenB := len(a), len(b)
	if lenA == 0 {
		return lenB
	}
	if lenB == 0 {
		return lenA
	}

	// Three rolling rows from levRowPool instead of a full (lenA+1)x(lenB+1)
	// matrix: the transposition term reads dp[i-2][j-2], so two rows are
	// not enough. r0 is dp[i-2], r1 is dp[i-1], r2 is the row being
	// computed; they rotate each iteration, so the per-call heap cost is
	// zero and the loop touches three cache-hot rows.
	rowsp := [3]*[]int{levRowPool.Get().(*[]int), levRowPool.Get().(*[]int), levRowPool.Get().(*[]int)}
	defer func() {
		for _, rp := range rowsp {
			*rp = (*rp)[:cap(*rp)]
			levRowPool.Put(rp)
		}
	}()
	r0 := (*rowsp[0])[:lenB+1]
	r1 := (*rowsp[1])[:lenB+1]
	r2 := (*rowsp[2])[:lenB+1]
	for j := 0; j <= lenB; j++ {
		r1[j] = j // dp[0][j]
	}
	// r0 is dp[-1] on the first iteration and is never read (the
	// transposition term requires i > 1), so it needs no initialisation.

	for i := 1; i <= lenA; i++ {
		r2[0] = i
		ai := a[i-1]
		for j := 1; j <= lenB; j++ {
			cost := 0
			if ai != b[j-1] {
				cost = 1
			}
			v := min(r1[j]+1, r2[j-1]+1, r1[j-1]+cost)
			if i > 1 && j > 1 && ai == b[j-2] && a[i-2] == b[j-1] {
				v = min(v, r0[j-2]+1)
			}
			r2[j] = v
		}
		r0, r1, r2 = r1, r2, r0
	}
	return r1[lenB]
}

// isSubsequence reports whether the runes of a appear, in order, within b.
func isSubsequence(a, b string) bool {
	if len(a) == 0 {
		return true
	}
	ar := []rune(a)
	i := 0
	for _, r := range b {
		if i < len(ar) && ar[i] == r {
			i++
			if i == len(ar) {
				return true
			}
		}
	}
	return false
}

// commonPrefixLen returns the length (in runes) of the shared prefix of a and b.
func commonPrefixLen(a, b string) int {
	n := 0
	for _, ra := range a {
		rb, size := utf8.DecodeRuneInString(b)
		if rb == utf8.RuneError && size == 0 {
			break
		}
		if ra != rb {
			break
		}
		n++
		b = b[size:]
	}
	return n
}

// simpleGenerateSuggestions is the brute-force implementation for small dictionaries.
func simpleGenerateSuggestions(word string, dictionary map[string]struct{}) []string {
	if len(word) > maxSuggestionWordLength {
		return []string{}
	}
	lowerWord := strings.ToLower(word)

	scored := []scoredWord{}
	for dictWord := range dictionary {
		// Optimization: skip comparing words with a length difference greater than the threshold.
		diff := len(dictWord) - len(lowerWord)
		if diff < 0 {
			diff = -diff
		}
		if diff > levenshteinThreshold {
			continue
		}

		distance := levenshteinDistance(lowerWord, dictWord)
		if distance <= levenshteinThreshold {
			scored = append(scored, scoredWord{word: dictWord, distance: distance})
		}
	}
	return rankSuggestions(scored, word)
}

// levenshteinDistance calculates the edit distance between two strings using
// dynamic programming with a rolling two-row table, so memory stays O(lenB)
// instead of O(lenA*lenB) and the tight loop touches cache-hot rows.
func levenshteinDistance(a, b string) int {
	// Guard against pathological input that would allocate huge DP tables.
	if len(a) > maxSuggestionWordLength || len(b) > maxSuggestionWordLength {
		if len(a) > len(b) {
			return len(a)
		}
		return len(b)
	}

	// Fast path: pure-ASCII strings index byte == rune, so the DP runs on raw
	// bytes with stack rows — zero heap allocation. Dictionary words and the
	// vast majority of typos are ASCII; the rune path below handles multibyte.
	if isASCII(a) && isASCII(b) {
		return levenshteinASCII(a, b)
	}

	runesA := []rune(a)
	runesB := []rune(b)
	lenA, lenB := len(runesA), len(runesB)
	if lenA == 0 {
		return lenB
	}
	if lenB == 0 {
		return lenA
	}

	prev := make([]int, lenB+1)
	cur := make([]int, lenB+1)
	for j := 0; j <= lenB; j++ {
		prev[j] = j
	}

	for i := 1; i <= lenA; i++ {
		cur[0] = i
		ai := runesA[i-1]
		for j := 1; j <= lenB; j++ {
			cost := 0
			if ai != runesB[j-1] {
				cost = 1
			}
			// min is a Go 1.21+ builtin.
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[lenB]
}

// levRowPool hands out single DP rows reused across levenshtein calls so the
// hot BK-tree search path allocates nothing per node visit. Rows are capped at
// maxSuggestionWordLength+1 ints (the length guard above ensures no call needs
// more). Buffers are returned full-length so every Get can slice [:lenB+1].
var levRowPool = sync.Pool{New: func() any {
	row := make([]int, maxSuggestionWordLength+1)
	return &row
}}

// levenshteinASCII is the byte-oriented variant of levenshteinDistance for
// pure-ASCII inputs, where each byte is one rune. It uses a single in-place DP
// row (the classic diagonal-carrying variant) drawn from levRowPool, so the
// per-call heap cost is zero and the inner loop touches one cache-hot row.
func levenshteinASCII(a, b string) int {
	lenA, lenB := len(a), len(b)
	if lenA == 0 {
		return lenB
	}
	if lenB == 0 {
		return lenA
	}
	rowp := levRowPool.Get().(*[]int)
	row := (*rowp)[:lenB+1]
	for j := 0; j <= lenB; j++ {
		row[j] = j
	}
	for i := 1; i <= lenA; i++ {
		prevDiag := row[0] // prev[j-1] for the first column
		row[0] = i
		ai := a[i-1]
		for j := 1; j <= lenB; j++ {
			cost := 0
			if ai != b[j-1] {
				cost = 1
			}
			old := row[j] // prev[j]
			// row[j] is prev[j] before the update, row[j-1] is cur[j-1]
			row[j] = min(old+1, row[j-1]+1, prevDiag+cost)
			prevDiag = old
		}
	}
	res := row[lenB]
	*rowp = (*rowp)[:cap(*rowp)]
	levRowPool.Put(rowp)
	return res
}

// isASCII reports whether every byte in s is below 0x80 (pure ASCII), so byte
// indexing and rune indexing are interchangeable.
func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// qwertyAdjacency maps a lowercase letter to the set of letters adjacent to it
// on a standard QWERTY keyboard (physical neighbors, same or neighboring row).
var qwertyAdjacency = map[byte]string{
	'q': "wa", 'w': "qesa", 'e': "wrds", 'r': "etfd", 't': "ryfg",
	'y': "tugh", 'u': "yihj", 'i': "uojk", 'o': "ipkl", 'p': "ol",
	'a': "qws", 's': "awed", 'd': "serf", 'f': "drtg", 'g': "ftyh",
	'h': "gyuj", 'j': "huik", 'k': "jiol", 'l': "kop",
	'z': "asx", 'x': "zsd", 'c': "xdf", 'v': "cfg", 'b': "vgh",
	'n': "bhj", 'm': "njk",
}

// keyboardAdjacent reports whether typo and word differ by exactly one
// single-character substitution where the differing letters are physically
// adjacent on a QWERTY keyboard (or are the same letter but a different
// position was typed). Equal-length words only; any other difference (insert,
// delete, transpose, multi-char) is not a keyboard slip and returns false.
func keyboardAdjacent(typo, word string) bool {
	if len(typo) != len(word) {
		return false
	}
	diff := 0
	at, aw := byte(0), byte(0)
	for i := 0; i < len(typo); i++ {
		if typo[i] != word[i] {
			diff++
			at, aw = typo[i], word[i]
		}
	}
	if diff != 1 {
		return false
	}
	neigh, ok := qwertyAdjacency[at]
	if !ok {
		return false
	}
	for j := 0; j < len(neigh); j++ {
		if neigh[j] == aw {
			return true
		}
	}
	return false
}
