package appcatalog

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"log/slog"
	"math/bits"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
)

// Layer 3 of recognition: HTTP fingerprints generated from ProjectDiscovery
// nuclei-templates (MIT), `http/technologies` and `http/exposed-panels`. The
// Guard fetches a unit's own published LAN port and hands the responses here;
// matching is pure and never performs I/O.

// HTTPObservation is one response the Guard received from a unit's port.
type HTTPObservation struct {
	// Path is the request path the response answers, after redirects.
	Path   string
	Status int
	Header http.Header
	// Body is the bounded response body.
	Body []byte
}

type fingerprintMatcher struct {
	Type            string   `json:"type"`
	Part            string   `json:"part"`
	Values          []string `json:"values"`
	Status          []int    `json:"status"`
	Condition       string   `json:"condition"`
	Negative        bool     `json:"negative"`
	CaseInsensitive bool     `json:"case_insensitive"`

	compiled    []*regexp.Regexp
	matchValues []string
	allCond     bool
}

type httpFingerprint struct {
	App       string               `json:"app"`
	Template  string               `json:"template"`
	Paths     []string             `json:"paths"`
	Condition string               `json:"condition"`
	Matchers  []fingerprintMatcher `json:"matchers"`

	positiveCount int
}

type faviconFingerprint struct {
	App  string `json:"app"`
	Hash int32  `json:"hash"`
}

type fingerprintFile struct {
	Schema  string               `json:"schema"`
	Sources []generatedSource    `json:"sources"`
	HTTP    []httpFingerprint    `json:"http"`
	Favicon []faviconFingerprint `json:"favicon"`
}

type fingerprintSet struct {
	http    []httpFingerprint
	favicon map[int32]string
	paths   []string
	sources []generatedSource
}

const (
	conditionAnd       = "and"
	matcherStatus      = "status"
	matcherWord        = "word"
	matcherRegex       = "regex"
	partBody           = "body"
	partHeader         = "header"
	partAll            = "all"
	maxFingerprintPath = 3
)

var loadFingerprints = sync.OnceValue(func() *fingerprintSet {
	set := &fingerprintSet{favicon: map[int32]string{}}
	raw, err := generatedFiles.ReadFile("generated/fingerprints.json")
	var file fingerprintFile
	if err == nil {
		err = json.Unmarshal(raw, &file)
	}
	if err != nil {
		slog.Error("generated HTTP fingerprints are invalid", "error", err)
		return set
	}
	set.sources = file.Sources
	pathCount := map[string]int{}
	for _, fingerprint := range file.HTTP {
		if lookupKnown(fingerprint.App, true) == nil {
			continue
		}
		positives, ok := compileMatchers(fingerprint.Matchers, fingerprint.Condition == conditionAnd)
		if !ok {
			continue
		}
		fingerprint.positiveCount = positives
		for index, path := range fingerprint.Paths {
			fingerprint.Paths[index] = normalizeFingerprintPath(path)
			if fingerprint.Paths[index] != "/" {
				pathCount[fingerprint.Paths[index]]++
			}
		}
		set.http = append(set.http, fingerprint)
	}
	for _, favicon := range file.Favicon {
		if _, taken := set.favicon[favicon.Hash]; !taken && lookupKnown(favicon.App, true) != nil {
			set.favicon[favicon.Hash] = favicon.App
		}
	}
	for path := range pathCount {
		set.paths = append(set.paths, path)
	}
	sort.Slice(set.paths, func(i, j int) bool {
		if pathCount[set.paths[i]] != pathCount[set.paths[j]] {
			return pathCount[set.paths[i]] > pathCount[set.paths[j]]
		}
		return set.paths[i] < set.paths[j]
	})
	if len(set.paths) > maxFingerprintPath {
		set.paths = set.paths[:maxFingerprintPath]
	}
	return set
})

// compileMatchers prepares a fingerprint's regexes and pre-lowercased word
// values. A fingerprint without a positive word or regex matcher, or with a
// pattern Go cannot compile, is dropped rather than matched weakly.
func compileMatchers(matchers []fingerprintMatcher, andCondition bool) (int, bool) {
	positives := positiveMatchers(matchers)
	if positives == 0 {
		return 0, false
	}
	for index := range matchers {
		matcher := &matchers[index]
		matcher.allCond = matcher.Condition == conditionAnd
		switch matcher.Type {
		case matcherRegex:
			for _, pattern := range matcher.Values {
				compiled, err := regexp.Compile(pattern)
				if err != nil {
					return 0, false
				}
				matcher.compiled = append(matcher.compiled, compiled)
			}
		case matcherWord:
			if matcher.CaseInsensitive {
				matcher.matchValues = make([]string, len(matcher.Values))
				for i, value := range matcher.Values {
					matcher.matchValues[i] = strings.ToLower(value)
				}
			} else {
				matcher.matchValues = matcher.Values
			}
		}
	}
	// Under "and", every matcher is a pure predicate that must succeed.
	// Evaluating O(1) status checks before word scans and regexes preserves
	// exact semantics while rejecting mismatches immediately.
	if andCondition && len(matchers) > 1 {
		sort.SliceStable(matchers, func(i, j int) bool {
			return matcherCostRank(matchers[i].Type) < matcherCostRank(matchers[j].Type)
		})
	}
	return positives, true
}

func matcherCostRank(kind string) int {
	switch kind {
	case matcherStatus:
		return 0
	case matcherWord:
		return 1
	case matcherRegex:
		return 2
	default:
		return 3
	}
}

func normalizeFingerprintPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" || !strings.HasPrefix(path, "/") {
		return "/"
	}
	return path
}

// FingerprintPaths are the extra request paths worth fetching after the root
// page: the most common login and panel paths of the fingerprint set. The
// list is short so a probe stays a handful of requests per port.
func FingerprintPaths() []string {
	return append([]string(nil), loadFingerprints().paths...)
}

// MatchHTTP names the application the observed responses come from, or "".
// A fingerprint whose own request path was observed wins over one matched on
// a different page; the more positive matchers, the better the match.
func MatchHTTP(observations []HTTPObservation) string {
	set := loadFingerprints()
	prepared := make([]preparedResponse, 0, len(observations))
	for _, observation := range observations {
		prepared = append(prepared, prepareResponse(observation))
	}
	best, bestScore := "", 0
	for index := range set.http {
		fingerprint := &set.http[index]
		for responseIndex := range prepared {
			response := &prepared[responseIndex]
			if !fingerprint.matches(response) {
				continue
			}
			score := 1 + fingerprint.positiveCount
			if slices.Contains(fingerprint.Paths, response.path) {
				score += 100
			}
			if score > bestScore || (score == bestScore && fingerprint.App < best) {
				best, bestScore = fingerprint.App, score
			}
		}
	}
	return best
}

// preparedResponse holds each matchable part of one response once in flat
// fields, so a few thousand matchers never hash maps or copy the body again.
type preparedResponse struct {
	path         string
	status       int
	body         string
	header       string
	all          string
	hasAll       bool
	bodyFolded   string
	hasBodyFold  bool
	headerFolded string
	hasHdrFold   bool
	allFolded    string
	hasAllFold   bool
}

func prepareResponse(observation HTTPObservation) preparedResponse {
	keys := make([]string, 0, len(observation.Header))
	headerLen := 0
	for key, values := range observation.Header {
		keys = append(keys, key)
		for _, value := range values {
			headerLen += len(key) + len(value) + 4
		}
	}
	sort.Strings(keys)
	var header strings.Builder
	header.Grow(headerLen)
	for _, key := range keys {
		for _, value := range observation.Header[key] {
			header.WriteString(key)
			header.WriteString(": ")
			header.WriteString(value)
			header.WriteString("\r\n")
		}
	}
	return preparedResponse{
		path:   normalizeFingerprintPath(observation.Path),
		status: observation.Status,
		body:   string(observation.Body),
		header: header.String(),
	}
}

func (r *preparedResponse) part(part string, fold bool) string {
	switch part {
	case partHeader:
		if !fold {
			return r.header
		}
		if !r.hasHdrFold {
			r.headerFolded = strings.ToLower(r.header)
			r.hasHdrFold = true
		}
		return r.headerFolded
	case partAll:
		if !r.hasAll {
			r.all = r.header + "\r\n" + r.body
			r.hasAll = true
		}
		if !fold {
			return r.all
		}
		if !r.hasAllFold {
			r.allFolded = strings.ToLower(r.all)
			r.hasAllFold = true
		}
		return r.allFolded
	default:
		if !fold {
			return r.body
		}
		if !r.hasBodyFold {
			r.bodyFolded = strings.ToLower(r.body)
			r.hasBodyFold = true
		}
		return r.bodyFolded
	}
}

func positiveMatchers(matchers []fingerprintMatcher) int {
	count := 0
	for _, matcher := range matchers {
		if !matcher.Negative && (matcher.Type == matcherWord || matcher.Type == matcherRegex) {
			count++
		}
	}
	return count
}

// matches applies the template's matchers-condition. Under "or" only a
// positive word or regex matcher can make the match: a status code or an
// absent word alone is true for almost every page.
func (f *httpFingerprint) matches(response *preparedResponse) bool {
	and := f.Condition == conditionAnd
	for index := range f.Matchers {
		matcher := &f.Matchers[index]
		matched := matcher.matches(response)
		if and && !matched {
			return false
		}
		if !and && matched && !matcher.Negative && matcher.Type != matcherStatus {
			return true
		}
	}
	return and
}

func (m *fingerprintMatcher) matches(response *preparedResponse) bool {
	var result bool
	switch m.Type {
	case matcherStatus:
		result = slices.Contains(m.Status, response.status)
	case matcherWord:
		values := m.matchValues
		if len(values) == 0 {
			values = m.Values
		}
		if len(values) > 0 {
			subject := response.part(m.Part, m.CaseInsensitive)
			if m.allCond {
				result = true
				for _, value := range values {
					if !strings.Contains(subject, value) {
						result = false
						break
					}
				}
			} else {
				for _, value := range values {
					if strings.Contains(subject, value) {
						result = true
						break
					}
				}
			}
		}
	case matcherRegex:
		if len(m.compiled) > 0 {
			subject := response.part(m.Part, false)
			if m.allCond {
				result = true
				for _, re := range m.compiled {
					if !re.MatchString(subject) {
						result = false
						break
					}
				}
			} else {
				for _, re := range m.compiled {
					if re.MatchString(subject) {
						result = true
						break
					}
				}
			}
		}
	default:
		return false
	}
	return result != m.Negative
}

// MatchFavicon names the application a favicon belongs to, by the Shodan-style
// hash nuclei uses: MurmurHash3 (x86, 32-bit, seed 0) of the body's
// MIME-wrapped base64 encoding.
func MatchFavicon(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	return loadFingerprints().favicon[FaviconHash(body)]
}

// FaviconHash is mmh3(base64_py(body)) as nuclei and Shodan compute it.
func FaviconHash(body []byte) int32 {
	encLen := base64.StdEncoding.EncodedLen(len(body))
	if encLen == 0 {
		// #nosec G115 -- the Shodan/nuclei favicon hash is the murmur3 uint32 reinterpreted as a signed int32 (two's complement); wrap-around is the definition.
		return int32(murmur3([]byte{'\n'}))
	}
	lines := (encLen + 75) / 76
	buf := make([]byte, encLen+lines)
	// Encode into the tail of buf so each 76-byte chunk shifts strictly left
	// when inserting newlines, completing the MIME wrap in one allocation.
	base64.StdEncoding.Encode(buf[lines:], body)
	src, dst := lines, 0
	rem := encLen
	for rem > 76 {
		copy(buf[dst:dst+76], buf[src:src+76])
		buf[dst+76] = '\n'
		src += 76
		dst += 77
		rem -= 76
	}
	copy(buf[dst:dst+rem], buf[src:src+rem])
	buf[dst+rem] = '\n'
	// #nosec G115 -- the Shodan/nuclei favicon hash is the murmur3 uint32 reinterpreted as a signed int32 (two's complement); wrap-around is the definition.
	return int32(murmur3(buf))
}

func murmur3(data []byte) uint32 {
	const c1, c2 = 0xcc9e2d51, 0x1b873593
	mix := func(k uint32) uint32 {
		k *= c1
		k = bits.RotateLeft32(k, 15)
		return k * c2
	}
	var hash uint32
	blocks := len(data) / 4
	for index := 0; index < blocks; index++ {
		hash ^= mix(binary.LittleEndian.Uint32(data[index*4:]))
		hash = bits.RotateLeft32(hash, 13)
		hash = hash*5 + 0xe6546b64
	}
	var tail uint32
	switch rest := data[blocks*4:]; len(rest) {
	case 3:
		tail ^= uint32(rest[2]) << 16
		fallthrough
	case 2:
		tail ^= uint32(rest[1]) << 8
		fallthrough
	case 1:
		tail ^= uint32(rest[0])
		hash ^= mix(tail)
	}
	// #nosec G115 -- murmur3 finalization mixes the input length modulo 2^32 by definition.
	hash ^= uint32(len(data))
	hash ^= hash >> 16
	hash *= 0x85ebca6b
	hash ^= hash >> 13
	hash *= 0xc2b2ae35
	hash ^= hash >> 16
	return hash
}
