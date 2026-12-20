package trakt

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/dango-service/dango/internal/model"
)

// CatalogOrder defines the episode numbering order.
type CatalogOrder = string

const (
	OrderAired    = "aired"
	OrderDVD      = "dvd"
	OrderAbsolute = "absolute"
	OrderUnknown  = "unknown"
)

// CatalogCoverage defines the completeness level of a catalog.
type CatalogCoverage = string

const (
	CoverageComplete    = "complete"
	CoveragePartial     = "partial"
	CoverageUnavailable = "unavailable"
)

// SeasonCoverage holds accredited coverage metadata for a single season.
type SeasonCoverage struct {
	SeasonNumber      int    `json:"season_number"`
	AiredEpisodes     int    `json:"aired_episodes"`
	AvailableEpisodes int    `json:"available_episodes"`
	IsDefinitive      bool   `json:"is_definitive"`
	TotalSource       string `json:"total_source"` // canonical_catalog | observed_source_prefix | ongoing_series | unknown
}

// EpisodeCatalog holds the episode list along with proven catalog metadata.
type EpisodeCatalog struct {
	Provider       string                 `json:"provider"`
	ShowID         string                 `json:"show_id"`
	ShowTitle      string                 `json:"show_title"`
	Order          string                 `json:"order"`
	Coverage       string                 `json:"coverage"`
	CoverageReason string                 `json:"coverage_reason"`
	FetchedAt      time.Time              `json:"fetched_at"`
	Seasons        map[int]SeasonCoverage `json:"seasons,omitempty"`
	Episodes       []catalogEpisode       `json:"episodes"`
}

type catalogEpisode struct {
	Season           int
	Number           int
	Title            string
	OriginalTitle    string
	ComparisonTitles map[string]string
	IDs              map[string]string
	TotalInSeason    int
	IsComplete       bool
	Order            string
	AiredDate        string
	DurationMs       int64
}

func targetEpisodeExists(targetEpisodes []catalogEpisode, season, episode int) bool {
	for _, ep := range targetEpisodes {
		if ep.Season == season && ep.Number == episode {
			return true
		}
	}
	return false
}

// suggestEpisodeBlock requires actual, unambiguous episode matches. Episode
// totals and offsets alone never establish a correspondence between catalogs.
func suggestEpisodeBlock(source, target []catalogEpisode, season, episode int, catalogs ...*EpisodeCatalog) *model.EpisodeSuggestion {
	var sourceCat, targetCat *EpisodeCatalog
	if len(catalogs) > 0 && catalogs[0] != nil {
		sourceCat = catalogs[0]
	}
	if len(catalogs) > 1 && catalogs[1] != nil {
		targetCat = catalogs[1]
	}

	sourceOrder := OrderUnknown
	targetOrder := OrderAired
	if sourceCat != nil && sourceCat.Order != "" {
		sourceOrder = sourceCat.Order
	}
	if targetCat != nil && targetCat.Order != "" {
		targetOrder = targetCat.Order
	}

	// Order check: detect difference between DVD, absolute, and aired orders.
	if sourceOrder != OrderUnknown && targetOrder != OrderUnknown && !strings.EqualFold(sourceOrder, targetOrder) {
		return &model.EpisodeSuggestion{
			SourceSeason:  season,
			SourceStart:   episode,
			SourceEnd:     episode,
			TargetSeason:  season,
			TargetStart:   episode,
			TargetEnd:     episode,
			MappingKind:   "other_reordering",
			Verification:  "unavailable",
			SourceOrder:   sourceOrder,
			TargetOrder:   targetOrder,
			Checks: []model.SuggestionCheck{
				{
					Code:    "order_compatibility",
					Passed:  false,
					Message: fmt.Sprintf("Diferencia de orden detectada: el origen utiliza orden %s y Trakt orden %s. No se puede calcular un desplazamiento de episodios.", strings.ToUpper(sourceOrder), strings.ToUpper(targetOrder)),
				},
			},
		}
	}

	// Catalog availability check:
	if targetCat != nil && targetCat.Coverage == CoverageUnavailable {
		return &model.EpisodeSuggestion{
			SourceSeason:  season,
			SourceStart:   episode,
			SourceEnd:     episode,
			TargetSeason:  season,
			TargetStart:   episode,
			TargetEnd:     episode,
			MappingKind:   "other_reordering",
			Verification:  "unavailable",
			Checks: []model.SuggestionCheck{
				{
					Code:    "target_catalog_available",
					Passed:  false,
					Message: "El catálogo de Trakt no está disponible temporalmente (timeout o error de red); no se puede certificar la ausencia ni unión de temporadas.",
				},
			},
		}
	}

	targetCoordinates := make(map[[2]int]bool)
	for _, ep := range target {
		coordinate := [2]int{ep.Season, ep.Number}
		if targetCoordinates[coordinate] {
			return nil
		}
		targetCoordinates[coordinate] = true
	}
	sourceIDs, targetIDs := make(map[string][]int), make(map[string][]int)
	sourceTitles, targetTitles := make(map[string][]int), make(map[string][]int)
	index := func(episodes []catalogEpisode, ids, titles map[string][]int) {
		for i, ep := range episodes {
			if ep.Number <= 0 || ep.Season < 0 {
				continue
			}
			for provider, value := range ep.IDs {
				if value != "" {
					key := provider + ":" + value
					ids[key] = append(ids[key], i)
				}
			}
			keys := make(map[string]bool)
			if title := episodeTitleKey(ep.Title); title != "" {
				keys[title] = true
			}
			if title := episodeTitleKey(ep.OriginalTitle); title != "" {
				keys[title] = true
			}
			for _, ct := range ep.ComparisonTitles {
				if title := episodeTitleKey(ct); title != "" {
					keys[title] = true
				}
			}
			for t := range keys {
				titles[t] = append(titles[t], i)
			}
		}
	}
	index(source, sourceIDs, sourceTitles)
	index(target, targetIDs, targetTitles)
	type match struct {
		source catalogEpisode
		target catalogEpisode
		by     string
		lang   string
	}
	matches := make(map[int]match)
	coordinates := make(map[int]bool)
	for _, src := range source {
		if src.Season != season || src.Number <= 0 {
			continue
		}
		if coordinates[src.Number] {
			return nil
		}
		coordinates[src.Number] = true
		candidates := make(map[int]bool)
		conflict := false
		for provider, value := range src.IDs {
			key := provider + ":" + value
			if value == "" || len(sourceIDs[key]) != 1 {
				continue
			}
			if len(targetIDs[key]) > 1 {
				conflict = true
			}
			for _, candidate := range targetIDs[key] {
				candidates[candidate] = true
			}
		}
		if conflict || len(candidates) > 1 {
			continue
		}
		matchedBy := "id"
		matchedLang := ""
		if len(candidates) == 0 {
			var matchingCandidate *int
			candidateTitleKeys := make(map[string]string)
			if t := episodeTitleKey(src.Title); t != "" {
				candidateTitleKeys[t] = ""
			}
			if t := episodeTitleKey(src.OriginalTitle); t != "" {
				candidateTitleKeys[t] = ""
			}
			for lang, ct := range src.ComparisonTitles {
				if t := episodeTitleKey(ct); t != "" {
					candidateTitleKeys[t] = lang
				}
			}
			for t, lang := range candidateTitleKeys {
				if len(sourceTitles[t]) == 1 && len(targetTitles[t]) == 1 {
					idx := targetTitles[t][0]
					if matchingCandidate == nil {
						candidateCopy := idx
						matchingCandidate = &candidateCopy
						matchedLang = lang
					} else if *matchingCandidate != idx {
						conflict = true
						break
					}
				}
			}
			if !conflict && matchingCandidate != nil {
				candidates[*matchingCandidate] = true
				matchedBy = "title"
			} else {
				continue
			}
		}
		for candidate := range candidates {
			contradiction := false
			for provider, value := range src.IDs {
				if other := target[candidate].IDs[provider]; value != "" && other != "" && value != other {
					contradiction = true
					break
				}
			}
			if contradiction {
				continue
			}
			matches[src.Number] = match{src, target[candidate], matchedBy, matchedLang}
		}
	}
	// Calculate previous regular episodes in source (exclude season 0/specials/OVAs)
	previousBlockCount := 0
	previousContinuous := true
	previousBlockSource := ""
	sourceCatalogComplete := false
	canonicalPrevTotal := 0
	hasCanonicalPrev := false

	if season > 1 {
		prevBySeason := make(map[int]map[int]bool)
		for _, ep := range source {
			if ep.Season > 0 && ep.Season < season && ep.Number > 0 {
				if prevBySeason[ep.Season] == nil {
					prevBySeason[ep.Season] = make(map[int]bool)
				}
				prevBySeason[ep.Season][ep.Number] = true
			}
		}
		totalPrev := 0
		for s := 1; s < season; s++ {
			eps := prevBySeason[s]
			if len(eps) == 0 {
				previousContinuous = false
				break
			}
			for n := 1; n <= len(eps); n++ {
				if !eps[n] {
					previousContinuous = false
					break
				}
			}
			if !previousContinuous {
				break
			}
			totalPrev += len(eps)
		}
		if previousContinuous && totalPrev > 0 {
			previousBlockCount = totalPrev
		}

		// Check accreditation
		isAccreditedCanonical := false
		isOngoing := false
		canonicalPrevTotal = 0
		hasCanonicalPrev = false
		if sourceCat != nil && sourceCat.Seasons != nil {
			allPrevDefinitive := true
			hasAllPrev := true
			for s := 1; s < season; s++ {
				cov, ok := sourceCat.Seasons[s]
				if !ok || !cov.IsDefinitive || cov.AiredEpisodes <= 0 {
					allPrevDefinitive = false
				}
				if !ok || cov.AiredEpisodes <= 0 {
					hasAllPrev = false
				} else {
					canonicalPrevTotal += cov.AiredEpisodes
				}
				if ok && (cov.TotalSource == "ongoing_series" || (!cov.IsDefinitive && cov.AiredEpisodes > 0)) {
					isOngoing = true
				}
			}
			if hasAllPrev && canonicalPrevTotal > 0 {
				hasCanonicalPrev = true
			}
			if allPrevDefinitive && canonicalPrevTotal == previousBlockCount {
				isAccreditedCanonical = true
			}
		} else {
			hasIncomplete := false
			hasComplete := false
			for _, ep := range source {
				if ep.Season > 0 && ep.Season < season {
					if ep.IsComplete {
						hasComplete = true
					} else {
						hasIncomplete = true
					}
				}
			}
			if hasComplete && !hasIncomplete && previousContinuous {
				isAccreditedCanonical = true
			}
		}

		if isOngoing {
			sourceCatalogComplete = false
			previousBlockSource = "ongoing_series"
		} else if isAccreditedCanonical {
			sourceCatalogComplete = true
			previousBlockSource = "canonical_catalog"
		} else if previousBlockCount > 0 {
			sourceCatalogComplete = false
			previousBlockSource = "observed_source_prefix"
		}
	}

	current, exists := matches[episode]
	start, end := episode, episode
	if exists {
		for {
			left, ok := matches[start-1]
			if !ok || left.target.Season != current.target.Season || left.target.Number != current.target.Number-(episode-(start-1)) {
				break
			}
			start--
		}
		for {
			right, ok := matches[end+1]
			if !ok || right.target.Season != current.target.Season || right.target.Number != current.target.Number+((end+1)-episode) {
				break
			}
			end++
		}
	}
	if !exists || (start == end && current.by != "id") {
		matchedTarget, _, _, seqStart, seqEnd, ok := findAirDateSequenceMatch(source, target, season, episode, previousBlockCount)
		if ok {
			sourceByNum := make(map[int]catalogEpisode)
			for _, ep := range source {
				if ep.Season == season && ep.Number > 0 {
					sourceByNum[ep.Number] = ep
				}
			}
			for n := seqStart; n <= seqEnd; n++ {
				sEp := sourceByNum[n]
				tEp := matchedTarget[n]
				matchedBy := "inferred"
				if sEp.AiredDate != "" && tEp.AiredDate != "" && airDatesMatch(sEp.AiredDate, tEp.AiredDate) {
					matchedBy = "air_date"
				}
				matches[n] = match{
					source: sEp,
					target: tEp,
					by:     matchedBy,
				}
			}
			current = matches[episode]
			start = seqStart
			end = seqEnd
			exists = true
		}
	}
	if !exists {
		return nil
	}
	if start == end && current.by != "id" {
		return nil
	}

	offset := current.target.Number - current.source.Number
	mappingKind := "other_reordering"
	if current.target.Season == season && offset == 0 {
		mappingKind = "same_numbering"
	} else if current.target.Season < season && offset > 0 {
		mappingKind = "merged_seasons"
	}

	matchedByIDCount := 0
	matchedByTitleCount := 0
	matchedByAirDateCount := 0
	matchedByInferredCount := 0
	for number := start; number <= end; number++ {
		if matches[number].by == "id" {
			matchedByIDCount++
		} else if matches[number].by == "title" {
			matchedByTitleCount++
		} else if matches[number].by == "air_date" {
			matchedByAirDateCount++
		} else if matches[number].by == "inferred" {
			matchedByInferredCount++
		}
	}
	matchedEpisodes := end - start + 1

	targetCatalogComplete := false
	targetCoverageReason := ""
	if targetCat != nil {
		targetCatalogComplete = targetCat.Coverage == CoverageComplete
		targetCoverageReason = targetCat.CoverageReason
	} else if len(target) > 0 {
		hasIncomplete := false
		hasCompleteFlag := false
		for _, ep := range target {
			if ep.IsComplete {
				hasCompleteFlag = true
			} else {
				hasIncomplete = true
			}
		}
		targetCatalogComplete = hasCompleteFlag && !hasIncomplete
	}

	checks := []model.SuggestionCheck{}
	if mappingKind == "merged_seasons" {
		// If Trakt already has an equivalent season, do not propose merging S2 to S1 without ID proof!
		targetHasSeason := false
		for _, ep := range target {
			if ep.Season == season && ep.Number > 0 {
				targetHasSeason = true
				break
			}
		}
		if targetHasSeason && matchedByIDCount < matchedEpisodes {
			checks = append(checks, model.SuggestionCheck{
				Code:    "target_season_exists",
				Passed:  false,
				Message: fmt.Sprintf("Trakt ya dispone de una temporada %d; se requiere identidad de ID en todos los episodios para confirmar una unificación a temporada %d.", season, current.target.Season),
			})
		}

		// Check 1: Previous block
		if previousBlockSource == "ongoing_series" {
			checks = append(checks, model.SuggestionCheck{
				Code:    "previous_block",
				Passed:  false,
				Message: "La primera temporada todavía está en emisión; el número actual de episodios emitidos no constituye un desplazamiento definitivo.",
			})
		} else if sourceCatalogComplete && offset == previousBlockCount {
			checks = append(checks, model.SuggestionCheck{
				Code:    "previous_block",
				Passed:  true,
				Message: fmt.Sprintf("El bloque anterior tiene %d episodios según el catálogo fuente completo.", previousBlockCount),
			})
		} else if hasCanonicalPrev && canonicalPrevTotal != previousBlockCount && offset == previousBlockCount {
			checks = append(checks, model.SuggestionCheck{
				Code:    "previous_block",
				Passed:  false,
				Message: fmt.Sprintf("El bloque anterior solo tiene %d episodios observados en la biblioteca local; no se puede certificar una temporada canónica completa de %d episodios ni proponer +%d como conclusión.", previousBlockCount, canonicalPrevTotal, offset),
			})
		} else if !sourceCatalogComplete && offset == previousBlockCount {
			checks = append(checks, model.SuggestionCheck{
				Code:    "previous_block",
				Passed:  true,
				Message: fmt.Sprintf("El bloque anterior tiene %d episodios observados.", previousBlockCount),
			})
		} else if previousBlockCount > 0 {
			checks = append(checks, model.SuggestionCheck{
				Code:    "previous_block",
				Passed:  false,
				Message: fmt.Sprintf("El recuento anterior (%d) discrepa del desplazamiento (%+d).", previousBlockCount, offset),
			})
		} else {
			checks = append(checks, model.SuggestionCheck{
				Code:    "previous_block",
				Passed:  false,
				Message: "No se pudo determinar con fiabilidad el total de episodios del bloque anterior.",
			})
		}

		// Check 2: Target segment
		targetStartNum := matches[start].target.Number
		targetEndNum := matches[end].target.Number
		hasAllTarget := true
		for n := targetStartNum; n <= targetEndNum; n++ {
			if !targetCoordinates[[2]int{current.target.Season, n}] {
				hasAllTarget = false
				break
			}
		}
		checks = append(checks, model.SuggestionCheck{
			Code:    "target_segment",
			Passed:  hasAllTarget,
			Message: fmt.Sprintf("El destino contiene el segmento %d–%d.", targetStartNum, targetEndNum),
		})

		if matchedByAirDateCount > 0 {
			msg := fmt.Sprintf("Coinciden las fechas de emisión de los %d episodios consecutivos (desplazamiento %+d); secuencia coherente sin contradicciones.", matchedByAirDateCount, offset)
			if matchedByInferredCount > 0 {
				msg = fmt.Sprintf("Coinciden las fechas de emisión de %d/%d episodios (desplazamiento %+d; %d inferidos en secuencia sin fecha).", matchedByAirDateCount, matchedEpisodes, offset, matchedByInferredCount)
			}
			checks = append(checks, model.SuggestionCheck{
				Code:    "air_date_sequence",
				Passed:  true,
				Message: msg,
			})
		}

		// Check 3: Episode identity
		if matchedByIDCount == matchedEpisodes {
			checks = append(checks, model.SuggestionCheck{
				Code:    "episode_identity",
				Passed:  true,
				Message: fmt.Sprintf("Identidad de episodios: %d/%d coinciden por ID.", matchedByIDCount, matchedEpisodes),
			})
		} else if matchedByIDCount > 0 && matchedByTitleCount > 0 {
			checks = append(checks, model.SuggestionCheck{
				Code:    "episode_identity",
				Passed:  matchedByIDCount+matchedByTitleCount == matchedEpisodes,
				Message: fmt.Sprintf("Identidad de episodios: %d por ID, %d por título canónico.", matchedByIDCount, matchedByTitleCount),
			})
		} else if matchedByTitleCount == matchedEpisodes {
			checks = append(checks, model.SuggestionCheck{
				Code:    "episode_identity",
				Passed:  true,
				Message: fmt.Sprintf("Identidad de episodios: %d/%d coinciden por título canónico único.", matchedByTitleCount, matchedEpisodes),
			})
		} else if matchedByAirDateCount > 0 {
			checks = append(checks, model.SuggestionCheck{
				Code:    "episode_identity",
				Passed:  false,
				Message: fmt.Sprintf("Identidad por secuencia de fechas de emisión (%d episodios); falta confirmación por ID directa.", matchedByAirDateCount),
			})
		} else {
			checks = append(checks, model.SuggestionCheck{
				Code:    "episode_identity",
				Passed:  false,
				Message: fmt.Sprintf("Identidad de episodios no demostrada: %d/%d coinciden por ID o título.", matchedByIDCount+matchedByTitleCount, matchedEpisodes),
			})
		}
	} else if mappingKind == "same_numbering" {
		if matchedByAirDateCount > 0 {
			msg := fmt.Sprintf("Coinciden las fechas de emisión de los %d episodios consecutivos.", matchedByAirDateCount)
			if matchedByInferredCount > 0 {
				msg = fmt.Sprintf("Coinciden las fechas de emisión de %d/%d episodios (%d inferidos en secuencia sin fecha).", matchedByAirDateCount, matchedEpisodes, matchedByInferredCount)
			}
			checks = append(checks, model.SuggestionCheck{
				Code:    "air_date_sequence",
				Passed:  true,
				Message: msg,
			})
		}
		checks = append(checks, model.SuggestionCheck{
			Code:    "episode_identity",
			Passed:  matchedByIDCount == matchedEpisodes,
			Message: fmt.Sprintf("Identidad de episodios: %d/%d coinciden por ID.", matchedByIDCount, matchedEpisodes),
		})
		checks = append(checks, model.SuggestionCheck{
			Code:    "coordinates",
			Passed:  true,
			Message: "Temporada y numeración idénticas entre fuente y destino.",
		})
	} else {
		if matchedByAirDateCount > 0 {
			msg := fmt.Sprintf("Coinciden las fechas de emisión de los %d episodios consecutivos.", matchedByAirDateCount)
			if matchedByInferredCount > 0 {
				msg = fmt.Sprintf("Coinciden las fechas de emisión de %d/%d episodios (%d inferidos en secuencia sin fecha).", matchedByAirDateCount, matchedEpisodes, matchedByInferredCount)
			}
			checks = append(checks, model.SuggestionCheck{
				Code:    "air_date_sequence",
				Passed:  true,
				Message: msg,
			})
		}
		checks = append(checks, model.SuggestionCheck{
			Code:    "episode_identity",
			Passed:  matchedByIDCount == matchedEpisodes,
			Message: fmt.Sprintf("Identidad de episodios: %d/%d coinciden por ID.", matchedByIDCount, matchedEpisodes),
		})
	}

	verification := "partial"
	allPassed := true
	for _, c := range checks {
		if !c.Passed {
			allPassed = false
			break
		}
	}
	if matchedByIDCount == matchedEpisodes && allPassed {
		verification = "verified"
	} else if matchedByAirDateCount > 0 {
		verification = "structural_hypothesis"
	} else if matchedByIDCount == 0 && matchedByTitleCount == 0 {
		verification = "structural_hypothesis"
	} else if matchedByTitleCount > 0 && matchedByIDCount < matchedEpisodes && allPassed {
		verification = "partial"
	} else if !allPassed {
		verification = "partial"
	}

	result := &model.EpisodeSuggestion{
		SourceSeason:          season,
		SourceStart:           start,
		SourceEnd:             end,
		TargetSeason:          current.target.Season,
		TargetStart:           matches[start].target.Number,
		TargetEnd:             matches[end].target.Number,
		MatchedEpisodes:       matchedEpisodes,
		Offset:                offset,
		MappingKind:           mappingKind,
		Verification:          verification,
		SourceOrder:           sourceOrder,
		TargetOrder:           targetOrder,
		SourceCatalogComplete: sourceCatalogComplete,
		TargetCatalogComplete: targetCatalogComplete,
		TargetCoverageReason:  targetCoverageReason,
		PreviousBlockCount:    previousBlockCount,
		PreviousBlockSource:   previousBlockSource,
		MatchedByIDCount:      matchedByIDCount,
		MatchedByTitleCount:   matchedByTitleCount,
		MatchedByAirDateCount: matchedByAirDateCount,
		Checks:                checks,
	}
	for number := start; number <= end; number++ {
		matched := matches[number]
		if matched.lang != "" && result.ComparisonLanguage == "" {
			result.ComparisonLanguage = matched.lang
		}
		result.Evidence = append(result.Evidence, model.EpisodeSuggestionEvidence{
			SourceEpisode: number,
			TargetEpisode: matched.target.Number,
			SourceTitle:   matched.source.Title,
			TargetTitle:   matched.target.Title,
			MatchedBy:     matched.by,
			Language:      matched.lang,
		})
	}
	return result
}

func episodeTitleKey(title string) string {
	var words strings.Builder
	letters := false
	for _, char := range strings.ToLower(strings.TrimSpace(title)) {
		if unicode.IsLetter(char) || unicode.IsDigit(char) {
			words.WriteRune(char)
			letters = letters || unicode.IsLetter(char)
		} else {
			words.WriteByte(' ')
		}
	}
	key := strings.Join(strings.Fields(words.String()), " ")
	if !letters || key == "" {
		return ""
	}
	parts := strings.Fields(key)
	if len(parts) <= 2 {
		switch parts[0] {
		case "episode", "ep", "episodio", "episódio", "episodi", "capitulo", "capítulo", "capítol", "chapter", "folge", "special", "ova", "oad":
			if len(parts) == 1 {
				return ""
			}
			if _, err := strconv.Atoi(parts[1]); err == nil {
				return ""
			}
		}
	}
	return key
}

func sortedCatalog(episodes []catalogEpisode) []catalogEpisode {
	sort.Slice(episodes, func(i, j int) bool {
		if episodes[i].Season != episodes[j].Season {
			return episodes[i].Season < episodes[j].Season
		}
		return episodes[i].Number < episodes[j].Number
	})
	return episodes
}

func parseAirDate(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	formats := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05Z07:00",
		"2006-01-02T15:04:05",
		"2006-01-02",
	}
	for _, f := range formats {
		if t, err := time.Parse(f, raw); err == nil {
			return t.UTC(), true
		}
	}
	if len(raw) >= 10 {
		if t, err := time.Parse("2006-01-02", raw[:10]); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func airDatesMatch(rawA, rawB string) bool {
	tA, okA := parseAirDate(rawA)
	tB, okB := parseAirDate(rawB)
	if !okA || !okB {
		return false
	}
	diff := tA.Sub(tB)
	if diff < 0 {
		diff = -diff
	}
	// Up to 36 hours tolerance for timezone differences & regional premieres
	return diff <= 36*time.Hour
}

func durationsCompatible(durA, durB int64) bool {
	if durA <= 0 || durB <= 0 {
		return true
	}
	diff := durA - durB
	if diff < 0 {
		diff = -diff
	}
	return diff <= 300000 // 5 minutes tolerance
}

func idsContradict(idsA, idsB map[string]string) bool {
	for p, vA := range idsA {
		if vB, ok := idsB[p]; ok && vA != "" && vB != "" && vA != vB {
			return true
		}
	}
	return false
}

func findAirDateSequenceMatch(source, target []catalogEpisode, season, episode, previousBlockCount int) (map[int]catalogEpisode, int, int, int, int, bool) {
	sourceByNum := make(map[int]catalogEpisode)
	for _, ep := range source {
		if ep.Season == season && ep.Number > 0 {
			sourceByNum[ep.Number] = ep
		}
	}
	currentSrc, hasCurrent := sourceByNum[episode]
	if !hasCurrent {
		return nil, 0, 0, 0, 0, false
	}

	targetByCoord := make(map[[2]int]catalogEpisode)
	var targetSeasons []int
	seenSeasons := make(map[int]bool)
	for _, ep := range target {
		if ep.Number > 0 && ep.Season >= 0 {
			targetByCoord[[2]int{ep.Season, ep.Number}] = ep
			if !seenSeasons[ep.Season] {
				seenSeasons[ep.Season] = true
				targetSeasons = append(targetSeasons, ep.Season)
			}
		}
	}

	type pair struct{ ts, offset int }
	seenPairs := make(map[pair]bool)
	var candidatePairs []pair

	addPair := func(ts, offset int) {
		p := pair{ts, offset}
		if !seenPairs[p] {
			seenPairs[p] = true
			candidatePairs = append(candidatePairs, p)
		}
	}

	if previousBlockCount > 0 {
		for _, ts := range targetSeasons {
			if ts < season {
				addPair(ts, previousBlockCount)
			}
		}
	}
	if currentSrc.AiredDate != "" {
		for _, tgt := range target {
			if tgt.AiredDate != "" && airDatesMatch(currentSrc.AiredDate, tgt.AiredDate) {
				addPair(tgt.Season, tgt.Number-episode)
			}
		}
	}
	for _, srcEp := range sourceByNum {
		if srcEp.AiredDate != "" {
			for _, tgt := range target {
				if tgt.AiredDate != "" && airDatesMatch(srcEp.AiredDate, tgt.AiredDate) {
					addPair(tgt.Season, tgt.Number-srcEp.Number)
				}
			}
		}
	}

	type candidateSeq struct {
		targetSeason    int
		offset          int
		start           int
		end             int
		matchedAirDates int
		score           int
	}

	var validCandidates []*candidateSeq
	for _, cp := range candidatePairs {
		ts := cp.ts
		offset := cp.offset

		currentTgt, existsTgt := targetByCoord[[2]int{ts, episode + offset}]
		if !existsTgt || idsContradict(currentSrc.IDs, currentTgt.IDs) {
			continue
		}
		if !durationsCompatible(currentSrc.DurationMs, currentTgt.DurationMs) {
			continue
		}
		if currentSrc.AiredDate != "" && currentTgt.AiredDate != "" && !airDatesMatch(currentSrc.AiredDate, currentTgt.AiredDate) {
			continue
		}

		start := episode
		for n := episode - 1; n >= 1; n-- {
			sEp, okS := sourceByNum[n]
			tEp, okT := targetByCoord[[2]int{ts, n + offset}]
			if !okS || !okT || idsContradict(sEp.IDs, tEp.IDs) || !durationsCompatible(sEp.DurationMs, tEp.DurationMs) {
				break
			}
			if sEp.AiredDate != "" && tEp.AiredDate != "" && !airDatesMatch(sEp.AiredDate, tEp.AiredDate) {
				break
			}
			start = n
		}

		end := episode
		for n := episode + 1; ; n++ {
			sEp, okS := sourceByNum[n]
			tEp, okT := targetByCoord[[2]int{ts, n + offset}]
			if !okS || !okT || idsContradict(sEp.IDs, tEp.IDs) || !durationsCompatible(sEp.DurationMs, tEp.DurationMs) {
				break
			}
			if sEp.AiredDate != "" && tEp.AiredDate != "" && !airDatesMatch(sEp.AiredDate, tEp.AiredDate) {
				break
			}
			end = n
		}

		matchedAirDates := 0
		maxConsecutiveDated := 0
		currConsecutiveDated := 0
		chronological := true
		var lastSrcTime time.Time
		var lastTgtTime time.Time
		for n := start; n <= end; n++ {
			sEp := sourceByNum[n]
			tEp := targetByCoord[[2]int{ts, n + offset}]

			sTime, okSrc := parseAirDate(sEp.AiredDate)
			tTime, okTgt := parseAirDate(tEp.AiredDate)

			if okSrc {
				if !lastSrcTime.IsZero() && sTime.Before(lastSrcTime) {
					chronological = false
					break
				}
				lastSrcTime = sTime
			}
			if okTgt {
				if !lastTgtTime.IsZero() && tTime.Before(lastTgtTime) {
					chronological = false
					break
				}
				lastTgtTime = tTime
			}

			if okSrc && okTgt && airDatesMatch(sEp.AiredDate, tEp.AiredDate) {
				matchedAirDates++
				currConsecutiveDated++
				if currConsecutiveDated > maxConsecutiveDated {
					maxConsecutiveDated = currConsecutiveDated
				}
			} else {
				currConsecutiveDated = 0
			}
		}

		if maxConsecutiveDated >= 2 && chronological {
			score := matchedAirDates*100 + (end - start + 1)
			if previousBlockCount > 0 && offset == previousBlockCount {
				score += 50
			}
			validCandidates = append(validCandidates, &candidateSeq{
				targetSeason:    ts,
				offset:          offset,
				start:           start,
				end:             end,
				matchedAirDates: matchedAirDates,
				score:           score,
			})
		}
	}

	if len(validCandidates) == 0 {
		return nil, 0, 0, 0, 0, false
	}

	var bestSeq *candidateSeq
	tied := false
	for _, cand := range validCandidates {
		if bestSeq == nil || cand.score > bestSeq.score {
			bestSeq = cand
			tied = false
		} else if cand.score == bestSeq.score && (cand.targetSeason != bestSeq.targetSeason || cand.offset != bestSeq.offset) {
			tied = true
		} else if cand.matchedAirDates == bestSeq.matchedAirDates && (cand.end-cand.start) == (bestSeq.end-bestSeq.start) && (cand.targetSeason != bestSeq.targetSeason || cand.offset != bestSeq.offset) {
			tied = true
		}
	}

	if tied || bestSeq == nil {
		return nil, 0, 0, 0, 0, false
	}

	matchedTarget := make(map[int]catalogEpisode)
	for n := bestSeq.start; n <= bestSeq.end; n++ {
		matchedTarget[n] = targetByCoord[[2]int{bestSeq.targetSeason, n + bestSeq.offset}]
	}
	return matchedTarget, bestSeq.targetSeason, bestSeq.offset, bestSeq.start, bestSeq.end, true
}
