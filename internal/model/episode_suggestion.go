package model

// EpisodeSuggestion is a finite, observed correspondence awaiting acceptance.
// Coordinates always belong to the named source and destination seasons.
type EpisodeSuggestion struct {
	SourceSeason          int                         `json:"source_season"`
	SourceStart           int                         `json:"source_start"`
	SourceEnd             int                         `json:"source_end"`
	TargetSeason          int                         `json:"target_season"`
	TargetStart           int                         `json:"target_start"`
	TargetEnd             int                         `json:"target_end"`
	MatchedEpisodes       int                         `json:"matched_episodes"`
	Offset                int                         `json:"offset"`
	MappingKind           string                      `json:"mapping_kind,omitempty"` // same_numbering | merged_seasons | other_reordering
	Verification          string                      `json:"verification,omitempty"` // verified | partial | structural_hypothesis | unavailable
	SourceOrder           string                      `json:"source_order,omitempty"` // aired | dvd | absolute | unknown
	TargetOrder           string                      `json:"target_order,omitempty"` // aired | dvd | absolute | unknown
	SourceCatalogComplete bool                        `json:"source_catalog_complete"`
	TargetCatalogComplete bool                        `json:"target_catalog_complete"`
	SourceCoverageReason  string                      `json:"source_coverage_reason,omitempty"`
	TargetCoverageReason  string                      `json:"target_coverage_reason,omitempty"`
	PreviousBlockCount    int                         `json:"previous_block_count,omitempty"`
	PreviousBlockSource   string                      `json:"previous_block_source,omitempty"`
	MatchedByIDCount      int                         `json:"matched_by_id_count"`
	MatchedByTitleCount   int                         `json:"matched_by_title_count"`
	MatchedByAirDateCount int                         `json:"matched_by_air_date_count,omitempty"`
	TotalInSeason         int                         `json:"total_in_season,omitempty"`
	EvidenceProvider      string                      `json:"evidence_provider,omitempty"`
	ComparisonLanguage    string                      `json:"comparison_language,omitempty"`
	Checks                []SuggestionCheck           `json:"checks,omitempty"`
	Evidence              []EpisodeSuggestionEvidence `json:"evidence"`
}

type SuggestionCheck struct {
	Code    string `json:"code"`
	Passed  bool   `json:"passed"`
	Message string `json:"message"`
}

type EpisodeSuggestionEvidence struct {
	SourceEpisode int    `json:"source_episode"`
	TargetEpisode int    `json:"target_episode"`
	SourceTitle   string `json:"source_title"`
	TargetTitle   string `json:"target_title"`
	MatchedBy     string `json:"matched_by"` // id | title | canonical_title
	Language      string `json:"language,omitempty"`
}
