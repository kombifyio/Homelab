package appcve

import (
	"math"
	"strings"
)

// Severity classes and the notice threshold (D-2026-11-12-06, the same as
// appreleases.HighCVSS).
const (
	HighCVSS         = 7.0
	SeverityCritical = "critical"
	SeverityHigh     = "high"
	SeverityMedium   = "medium"
	SeverityLow      = "low"
	// SeverityUnrated: no score this package can compute (a CVSS v4-only
	// vector, or none at all). Never treated as harmless.
	SeverityUnrated = "unrated"
)

// scoreSeverity computes the base score of one OSV severity entry. CVSS v3.x
// and v2 are computed; v4 is not, so a v4-only advisory stays unrated.
func scoreSeverity(kind, score string) (float64, bool) {
	score = strings.TrimSpace(score)
	switch kind {
	case "CVSS_V3":
		if strings.HasPrefix(score, "CVSS:3.0/") || strings.HasPrefix(score, "CVSS:3.1/") {
			return computeCVSSv3BaseScore(score)
		}
	case "CVSS_V2":
		return computeCVSSv2BaseScore(score)
	}
	return 0, false
}

// computeCVSSv2BaseScore implements the CVSS v2 base equation.
func computeCVSSv2BaseScore(vector string) (float64, bool) {
	vector = strings.Trim(strings.TrimPrefix(strings.TrimSpace(vector), "CVSS:2.0/"), "()")
	metrics := map[string]string{}
	for _, part := range strings.Split(vector, "/") {
		k, v, ok := strings.Cut(part, ":")
		if !ok {
			return 0, false
		}
		metrics[k] = v
	}
	cia := map[string]float64{"N": 0, "P": 0.275, "C": 0.660}
	av, okAV := map[string]float64{"L": 0.395, "A": 0.646, "N": 1.0}[metrics["AV"]]
	ac, okAC := map[string]float64{"H": 0.35, "M": 0.61, "L": 0.71}[metrics["AC"]]
	au, okAu := map[string]float64{"M": 0.45, "S": 0.56, "N": 0.704}[metrics["Au"]]
	c, okC := cia[metrics["C"]]
	i, okI := cia[metrics["I"]]
	a, okA := cia[metrics["A"]]
	if !okAV || !okAC || !okAu || !okC || !okI || !okA {
		return 0, false
	}
	impact := 10.41 * (1 - (1-c)*(1-i)*(1-a))
	if impact == 0 {
		return 0, true
	}
	exploitability := 20 * av * ac * au
	return math.Round(((0.6*impact)+(0.4*exploitability)-1.5)*1.176*10) / 10, true
}

type cvssv3Weights struct {
	av, ac, pr, ui float64
	c, i, a        float64
	scopeChanged   bool
}

func parseCVSSv3Weights(vector string) (cvssv3Weights, bool) {
	parts := strings.Split(vector, "/")
	if len(parts) < 9 {
		return cvssv3Weights{}, false
	}
	metrics := make(map[string]string, len(parts)-1)
	for _, part := range parts[1:] {
		k, v, ok := strings.Cut(part, ":")
		if !ok {
			return cvssv3Weights{}, false
		}
		metrics[k] = v
	}
	scope := metrics["S"]
	if scope != "U" && scope != "C" {
		return cvssv3Weights{}, false
	}
	prTable := map[string]float64{"N": 0.85, "L": 0.62, "H": 0.27}
	if scope == "C" {
		prTable = map[string]float64{"N": 0.85, "L": 0.68, "H": 0.50}
	}
	cia := map[string]float64{"N": 0.0, "L": 0.22, "H": 0.56}
	av, okAV := map[string]float64{"N": 0.85, "A": 0.62, "L": 0.55, "P": 0.2}[metrics["AV"]]
	ac, okAC := map[string]float64{"L": 0.77, "H": 0.44}[metrics["AC"]]
	pr, okPR := prTable[metrics["PR"]]
	ui, okUI := map[string]float64{"N": 0.85, "R": 0.62}[metrics["UI"]]
	c, okC := cia[metrics["C"]]
	i, okI := cia[metrics["I"]]
	a, okA := cia[metrics["A"]]
	if !okAV || !okAC || !okPR || !okUI || !okC || !okI || !okA {
		return cvssv3Weights{}, false
	}
	return cvssv3Weights{
		av: av, ac: ac, pr: pr, ui: ui, c: c, i: i, a: a, scopeChanged: scope == "C",
	}, true
}

// computeCVSSv3BaseScore implements the FIRST CVSS v3.0 / v3.1 base score
// specification without external dependencies.
func computeCVSSv3BaseScore(vector string) (float64, bool) {
	w, ok := parseCVSSv3Weights(vector)
	if !ok {
		return 0, false
	}
	iss := 1.0 - ((1.0 - w.c) * (1.0 - w.i) * (1.0 - w.a))
	var impact float64
	if !w.scopeChanged {
		impact = 6.42 * iss
	} else {
		impact = 7.52*(iss-0.029) - 3.25*math.Pow(iss-0.02, 15)
	}
	if impact <= 0 {
		return 0.0, true
	}
	exploitability := 8.22 * w.av * w.ac * w.pr * w.ui
	if !w.scopeChanged {
		return roundUp1(math.Min(impact+exploitability, 10.0)), true
	}
	return roundUp1(math.Min(1.08*(impact+exploitability), 10.0)), true
}

func roundUp1(val float64) float64 {
	intInput := math.Round(val * 100000)
	if int(intInput)%10000 == 0 {
		return intInput / 100000.0
	}
	return (math.Floor(intInput/10000.0) + 1.0) / 10.0
}

func severityFromCVSS(score float64) string {
	switch {
	case score >= 9.0:
		return SeverityCritical
	case score >= HighCVSS:
		return SeverityHigh
	case score >= 4.0:
		return SeverityMedium
	default:
		return SeverityLow
	}
}

// severityFromLabel reads a database severity label whose classes follow the
// CVSS bands (GitHub advisories: LOW, MODERATE, HIGH, CRITICAL). Any other
// label is not a CVSS class and stays unrated.
func severityFromLabel(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "CRITICAL":
		return SeverityCritical
	case "HIGH":
		return SeverityHigh
	case "MODERATE", "MEDIUM":
		return SeverityMedium
	case "LOW":
		return SeverityLow
	default:
		return SeverityUnrated
	}
}
