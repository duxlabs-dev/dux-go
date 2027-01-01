package lyrics

import (
	"math"
	"slices"
	"sort"
	"strings"
)

const (
	endSlack Seconds = 3
	// Catalogs round lengths to whole seconds, so short tracks need the floor.
	minLengthSlack Seconds = 2
	minAgreeBand   Seconds = 0.25
)

const (
	minAgreeLines = 3
	lengthShare   = 0.01
	// Gaps within one band count as agreement, so word sync and provider order decide between them.
	agreeBandShare = 0.001
	// Bounds the LCS table, which is quadratic in line count, against oversized provider responses.
	maxAlignCells = 250_000
)

type candidate struct {
	priority  int
	result    *Result
	cues      []Line
	plausible bool
	verified  bool
	vouched   bool
	timed     bool
	nearest   Seconds
}

func (c *candidate) trusted() bool { return c.verified || c.vouched }

// pick prefers lyrics whose reported length matches the track or whose timing agrees
// with such lyrics, then the ones whose timing sits closest to another provider's.
// Among those that agree, word sync wins, then provider order.
func pick(req Request, responses []providerResponse) *Result {
	candidates := make([]*candidate, 0, len(responses))
	for i, response := range responses {
		if response.result == nil || !response.result.Found {
			continue
		}
		lyrics := &response.result.Lyrics
		lines := cues(lyrics)
		candidates = append(candidates, &candidate{
			priority:  i,
			result:    response.result,
			cues:      lines,
			plausible: problemWith(req, lyrics) == "",
			verified:  req.seconds() > 0 && lyrics.DurationMS > 0,
			timed:     len(lines) > 0,
			nearest:   Seconds(math.Inf(1)),
		})
	}
	if len(candidates) == 0 {
		return nil
	}
	band := max(minAgreeBand, Seconds(req.seconds())*agreeBandShare)
	for i, a := range candidates {
		for _, b := range candidates[i+1:] {
			if !a.plausible || !b.plausible {
				continue
			}
			gap, ok := medianGap(a.cues, b.cues)
			if !ok {
				continue
			}
			a.nearest = min(a.nearest, gap)
			b.nearest = min(b.nearest, gap)
			if gap < band {
				a.vouched = a.vouched || b.verified
				b.vouched = b.vouched || a.verified
			}
		}
	}
	best := slices.MinFunc(candidates, func(a, b *candidate) int {
		switch {
		case a.plausible != b.plausible:
			return boolOrder(a.plausible)
		case a.timed != b.timed:
			return boolOrder(a.timed)
		case a.trusted() != b.trusted():
			return boolOrder(a.trusted())
		}
		if bandA, bandB := math.Floor(float64(a.nearest/band)), math.Floor(float64(b.nearest/band)); bandA != bandB {
			return boolOrder(bandA < bandB)
		}
		if wordsA, wordsB := a.result.wordSynced(), b.result.wordSynced(); wordsA != wordsB {
			return boolOrder(wordsA)
		}
		return a.priority - b.priority
	})
	return best.result
}

func boolOrder(first bool) int {
	if first {
		return -1
	}
	return 1
}

func cues(lyrics *Lyrics) []Line {
	var lines []Line
	for _, line := range lyrics.Synced {
		if line.Background || strings.TrimSpace(line.Text) == "" {
			continue
		}
		lines = append(lines, line)
	}
	return lines
}

// problemWith finds lyrics timed for another cut, such as a music video with intro footage.
func problemWith(req Request, lyrics *Lyrics) Problem {
	want := Seconds(req.seconds())
	if want == 0 {
		return ""
	}
	if reported := milliseconds(lyrics.DurationMS); lyrics.DurationMS > 0 && max(reported-want, want-reported) > max(minLengthSlack, want*lengthShare) {
		return ProblemLength
	}
	if lines := cues(lyrics); len(lines) > 0 && lines[len(lines)-1].Start > want+endSlack {
		return ProblemOverrun
	}
	return ""
}

// medianGap aligns lines by text and compares their starts. A constant offset or
// a drift both raise the median.
func medianGap(a, b []Line) (Seconds, bool) {
	gaps := alignedGaps(a, b)
	if len(gaps) < minAgreeLines {
		return 0, false
	}
	sort.Slice(gaps, func(i, j int) bool { return gaps[i] < gaps[j] })
	return gaps[len(gaps)/2], true
}

func alignedGaps(a, b []Line) []Seconds {
	if len(a)*len(b) > maxAlignCells {
		return nil
	}
	textA, textB := lineTexts(a), lineTexts(b)
	// Longest common subsequence keeps repeated choruses paired in order.
	table := make([][]int, len(a)+1)
	for i := range table {
		table[i] = make([]int, len(b)+1)
	}
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			switch {
			case textA[i] != "" && textA[i] == textB[j]:
				table[i][j] = table[i+1][j+1] + 1
			case table[i+1][j] >= table[i][j+1]:
				table[i][j] = table[i+1][j]
			default:
				table[i][j] = table[i][j+1]
			}
		}
	}
	var gaps []Seconds
	for i, j := 0, 0; i < len(a) && j < len(b); {
		switch {
		case textA[i] != "" && textA[i] == textB[j]:
			gaps = append(gaps, max(a[i].Start-b[j].Start, b[j].Start-a[i].Start))
			i++
			j++
		case table[i+1][j] >= table[i][j+1]:
			i++
		default:
			j++
		}
	}
	return gaps
}

func lineTexts(lines []Line) []string {
	texts := make([]string, len(lines))
	for i, line := range lines {
		texts[i] = searchable(line.Text)
	}
	return texts
}
