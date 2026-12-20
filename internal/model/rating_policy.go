package model

// Empty override fields inherit from the next broader scope.
type RatingPolicy struct {
	ValueSource string `json:"value_source,omitempty"`
	Overwrite   string `json:"overwrite,omitempty"`
	Import      string `json:"import,omitempty"`
	Weighted    *bool  `json:"weighted,omitempty"`
}

type RatingPolicySetting struct {
	Scope  string       `json:"scope"`
	Key    string       `json:"key"`
	Policy RatingPolicy `json:"policy"`
}

type RatingGroupMember struct {
	LibraryID string   `json:"library_id"`
	Title     string   `json:"title,omitempty"`
	Score     *float64 `json:"score,omitempty"`
	Weight    float64  `json:"weight"`
	Intent    int64    `json:"intent"`
}

type RatingGroup struct {
	ID                string              `json:"id"`
	Tracker           string              `json:"tracker"`
	MediaType         string              `json:"media_type"`
	TargetID          string              `json:"target_id"`
	Title             string              `json:"title"`
	ManualScore       *float64            `json:"manual_score"`
	SelectedLibraryID string              `json:"selected_library_id"`
	Revision          int64               `json:"revision"`
	Members           []RatingGroupMember `json:"members"`
	Policy            RatingPolicy        `json:"policy"`
	Override          RatingPolicy        `json:"override"`
	RemoteScore       *float64            `json:"remote_score"`
}

type RatingConflict struct {
	EventID   string   `json:"event_id"`
	GroupID   string   `json:"group_id"`
	Tracker   string   `json:"tracker"`
	Title     string   `json:"title"`
	TargetID  string   `json:"target_id"`
	Requested float64  `json:"requested"`
	Remote    *float64 `json:"remote"`
	Reason    string   `json:"reason"`
}
