package mappings

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// OverrideRangeLimit is the sentinel upper bound used for open-ended ranges (e.g. "1-").
const OverrideRangeLimit = 2147483647

const maxExpandedSegments = 4096

// EpisodeSegment represents a contiguous inclusive episode or chapter interval.
// End == OverrideRangeLimit marks an open-ended interval ("10-").
type EpisodeSegment struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

// CompiledEpisodeBlock is an immutable matcher/translator for an episode expression block.
type CompiledEpisodeBlock struct {
	Action       string
	SrcSegments  []EpisodeSegment
	SrcCount     int  // >0 when finite; -1 when open-ended
	TargetStart  int
	TargetEnd    int  // OverrideRangeLimit when open-ended
	TargetOpen   bool
	Ratio        int
	ExplicitMap  map[int]int // used when target expression contains comma-separated discrete targets
	TargetID     string
	TargetSeason *int
}

// ParseSourceSegments parses AniBridge-style source expressions:
//   - "5"
//   - "1-12"
//   - "1-"
//   - "1,3,5-8"
//   - "1,3,10-"
func ParseSourceSegments(expr string) ([]EpisodeSegment, int, error) {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return nil, 0, errors.New("source range expression is required")
	}
	if strings.Contains(trimmed, "|") {
		return nil, 0, errors.New("source expression cannot contain ratio modifier |")
	}
	parts := strings.Split(trimmed, ",")
	segments := make([]EpisodeSegment, 0, len(parts))
	total := 0
	openSeen := false
	for i, raw := range parts {
		if openSeen {
			return nil, 0, errors.New("open-ended segment must be the final segment")
		}
		segStr := strings.TrimSpace(raw)
		if segStr == "" {
			return nil, 0, errors.New("empty episode segment")
		}
		start, end, openEnded, err := parseOpenRangeAllowLimit(segStr)
		if err != nil {
			return nil, 0, err
		}
		if openEnded {
			if i != len(parts)-1 {
				return nil, 0, errors.New("open-ended segment must be the final segment")
			}
			openSeen = true
			end = OverrideRangeLimit
		} else {
			count := end - start + 1
			if count <= 0 {
				return nil, 0, fmt.Errorf("invalid range %q", segStr)
			}
			total += count
		}
		segments = append(segments, EpisodeSegment{Start: start, End: end})
	}
	if openSeen {
		total = -1
	}
	return segments, total, nil
}

func parseOpenRangeAllowLimit(s string) (start, end int, openEnded bool, err error) {
	s = strings.TrimSpace(s)
	for _, ch := range s {
		if ch != '-' && (ch < '0' || ch > '9') {
			return 0, 0, false, fmt.Errorf("invalid range %q: use numbers, ranges (1-12), open ranges (1-), or lists (1,3,5-8)", s)
		}
	}
	parts := strings.Split(s, "-")
	if len(parts) > 2 {
		return 0, 0, false, fmt.Errorf("invalid range %q", s)
	}
	parsedStart, err := strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 32)
	if err != nil || parsedStart < 1 {
		return 0, 0, false, errors.New("range numbers must be positive integers")
	}
	if len(parts) == 1 {
		return int(parsedStart), int(parsedStart), false, nil
	}
	endStr := strings.TrimSpace(parts[1])
	if endStr == "" {
		return int(parsedStart), OverrideRangeLimit, true, nil
	}
	parsedEnd, err := strconv.ParseInt(endStr, 10, 32)
	if err != nil || parsedEnd < parsedStart {
		return 0, 0, false, errors.New("range end must be an integer greater than or equal to its start")
	}
	return int(parsedStart), int(parsedEnd), false, nil
}

// SourceExprBounds returns the min start and max end covered by srcExpr.
func SourceExprBounds(srcExpr string) (int, int, error) {
	segs, _, err := ParseSourceSegments(srcExpr)
	if err != nil {
		return 0, 0, err
	}
	minStart := segs[0].Start
	maxEnd := segs[0].End
	for _, seg := range segs[1:] {
		if seg.Start < minStart {
			minStart = seg.Start
		}
		if seg.End > maxEnd {
			maxEnd = seg.End
		}
	}
	return minStart, maxEnd, nil
}

// CompileEpisodeBlock validates and compiles an episode override or mapping block.
func CompileEpisodeBlock(action, srcExpr, targetExpr string) (*CompiledEpisodeBlock, error) {
	normAction := strings.ToLower(strings.TrimSpace(action))
	if normAction == "" {
		normAction = "map"
	}
	if normAction == "ignore" {
		normAction = "skip"
	}
	if normAction != "map" && normAction != "skip" {
		return nil, fmt.Errorf("unsupported action %q: must be map or skip", action)
	}

	srcSegs, srcCount, err := ParseSourceSegments(srcExpr)
	if err != nil {
		return nil, fmt.Errorf("Invalid source range: %w", err)
	}
	compiled := &CompiledEpisodeBlock{
		Action:      normAction,
		SrcSegments: srcSegs,
		SrcCount:    srcCount,
	}
	if normAction == "skip" {
		return compiled, nil
	}

	cleanTarget := strings.TrimSpace(targetExpr)
	if cleanTarget == "" {
		cleanTarget = "1-"
	}
	baseTarget, ratio, hasRatio, ratioErr := splitRangeAndRatio(cleanTarget)
	if ratioErr != nil {
		return nil, fmt.Errorf("Invalid target range: %w", ratioErr)
	}
	if hasRatio && ratio == 1 {
		ratio = 0
	}
	compiled.Ratio = ratio

	if strings.Contains(baseTarget, ",") {
		if srcCount < 0 {
			return nil, errors.New("Invalid target range: comma-separated target list cannot pair with an open-ended source range")
		}
		srcList, okSrc := expandSegmentsList(srcSegs)
		dstList, okDst := expandEpisodeSegments(baseTarget)
		if !okSrc || !okDst {
			return nil, errors.New("Invalid target range: comma-separated list exceeds bounds or contains invalid segments")
		}
		explicit := make(map[int]int, len(srcList))
		switch {
		case ratio == 0:
			if len(srcList) != len(dstList) {
				return nil, errors.New("Source and target ranges must contain the same number of episodes or chapters")
			}
			for i, srcEp := range srcList {
				explicit[srcEp] = dstList[i]
			}
		case ratio < 0:
			span := -ratio
			for i, srcEp := range srcList {
				if i*span >= len(dstList) {
					return nil, errors.New("Invalid target range: ratio span exceeds target episode list")
				}
				endIdx := (i+1)*span - 1
				if endIdx >= len(dstList) {
					endIdx = len(dstList) - 1
				}
				explicit[srcEp] = dstList[endIdx]
			}
		case ratio > 1:
			for i, srcEp := range srcList {
				idx := i / ratio
				if idx >= len(dstList) {
					return nil, errors.New("Invalid target range: ratio exceeds target episode list")
				}
				explicit[srcEp] = dstList[idx]
			}
		}
		compiled.ExplicitMap = explicit
		return compiled, nil
	}

	targetStart, targetEnd, targetOpen, targetErr := parseOpenRangeAllowLimit(baseTarget)
	if targetErr != nil {
		return nil, fmt.Errorf("Invalid target range: %w", targetErr)
	}
	if ratio == 0 && srcCount > 0 && !targetOpen {
		targetCount := targetEnd - targetStart + 1
		if targetCount != srcCount {
			return nil, errors.New("Source and target ranges must contain the same number of episodes or chapters")
		}
	}
	if ratio == 0 && srcCount > 0 && int64(targetStart)+int64(srcCount-1) > OverrideRangeLimit {
		return nil, errors.New("Mapped target range exceeds the maximum episode or chapter number")
	}

	compiled.TargetStart = targetStart
	compiled.TargetEnd = targetEnd
	compiled.TargetOpen = targetOpen
	return compiled, nil
}

func expandSegmentsList(segs []EpisodeSegment) ([]int, bool) {
	out := make([]int, 0, len(segs))
	for _, seg := range segs {
		if seg.End == OverrideRangeLimit || seg.End < seg.Start {
			return nil, false
		}
		if seg.End-seg.Start+1 > maxExpandedSegments || len(out)+(seg.End-seg.Start+1) > maxExpandedSegments {
			return nil, false
		}
		for n := seg.Start; n <= seg.End; n++ {
			out = append(out, n)
		}
	}
	return out, len(out) > 0
}

// Match evaluates whether episode falls inside SrcSegments and returns (mappedEpisode, true).
// For action="skip", mappedEpisode is 0 when matched=true.
func (c *CompiledEpisodeBlock) Match(episode int) (int, bool) {
	if c == nil || episode < 1 {
		return episode, false
	}
	offset := 0
	found := false
	for _, seg := range c.SrcSegments {
		if episode >= seg.Start && episode <= seg.End {
			offset += episode - seg.Start
			found = true
			break
		}
		if seg.End == OverrideRangeLimit {
			break
		}
		offset += seg.End - seg.Start + 1
	}
	if !found {
		return episode, false
	}
	if c.Action == "skip" {
		return 0, true
	}
	if c.ExplicitMap != nil {
		if mapped, ok := c.ExplicitMap[episode]; ok && mapped > 0 {
			return mapped, true
		}
		return episode, false
	}

	var targetEpisode int
	switch {
	case c.Ratio > 1:
		targetEpisode = c.TargetStart + offset/c.Ratio
	case c.Ratio < 0:
		span := -c.Ratio
		targetEpisode = c.TargetStart + (offset+1)*span - 1
		if !c.TargetOpen && c.TargetEnd > 0 && targetEpisode > c.TargetEnd {
			prevStart := c.TargetStart + offset*span
			if prevStart > c.TargetEnd {
				return episode, false
			}
			targetEpisode = c.TargetEnd
		}
		return targetEpisode, targetEpisode > 0
	default:
		if int64(c.TargetStart)+int64(offset) > OverrideRangeLimit {
			return episode, false
		}
		targetEpisode = c.TargetStart + offset
	}
	if !c.TargetOpen && c.TargetEnd > 0 && targetEpisode > c.TargetEnd {
		return episode, false
	}
	return targetEpisode, targetEpisode > 0
}

// FormatCanonicalRange formats a single start-end interval cleanly.
func FormatCanonicalRange(start, end int) string {
	if end >= OverrideRangeLimit {
		return strconv.Itoa(start) + "-"
	}
	if start == end {
		return strconv.Itoa(start)
	}
	return fmt.Sprintf("%d-%d", start, end)
}
