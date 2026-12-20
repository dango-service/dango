package silo

import (
	"encoding/json"
	"fmt"
)

type Page struct {
	HasMore    bool   `json:"has_more"`
	NextCursor string `json:"next_cursor"`
}
type Collection[T any] struct {
	Items []T  `json:"items"`
	Page  Page `json:"page"`
}

func (c *Collection[T]) UnmarshalJSON(data []byte) error {
	var raw struct {
		Items *[]T `json:"items"`
		Page  Page `json:"page"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw.Items == nil {
		return fmt.Errorf("missing Silo v2 items array")
	}
	c.Items, c.Page = *raw.Items, raw.Page
	return nil
}

type Profile struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	HasPIN bool   `json:"has_pin"`
}
type Library struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}
type Progress struct {
	ItemID    string  `json:"media_item_id"`
	Completed bool    `json:"completed"`
	UpdatedAt string  `json:"updated_at"`
	Position  float64 `json:"position_seconds"`
	Duration  float64 `json:"duration_seconds"`
}

func (p *Progress) UnmarshalJSON(data []byte) error {
	type wireProgress Progress
	var value wireProgress
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if value.ItemID == "" || fields["completed"] == nil || string(fields["completed"]) == "null" || fields["updated_at"] == nil {
		return fmt.Errorf("Silo progress is missing its item, completed flag or source timestamp")
	}
	*p = Progress(value)
	return nil
}

type Item struct {
	ID            string   `json:"content_id"`
	Type          string   `json:"type"`
	Title         string   `json:"title"`
	OriginalTitle string   `json:"original_title"`
	SeriesID      string   `json:"series_id"`
	SeriesTitle   string   `json:"series_title"`
	TVDB          string   `json:"tvdb_id"`
	TMDB          string   `json:"tmdb_id"`
	IMDB          string   `json:"imdb_id"`
	Year          int      `json:"year"`
	Season        *int     `json:"season_number"`
	Episode       *int     `json:"episode_number"`
	Genres        []string `json:"genres"`
	Keywords      []string `json:"keywords"`
	Poster        string   `json:"poster_url"`
}

type Season struct {
	Number int `json:"season_number"`
	Count  int `json:"episode_count"`
}
type Episode struct {
	ID      string `json:"content_id"`
	Season  int    `json:"season_number"`
	Number  int    `json:"episode_number"`
	Title   string `json:"title"`
	TVDB    string `json:"tvdb_id"`
	TMDB    string `json:"tmdb_id"`
	IMDB    string `json:"imdb_id"`
	Aired   string `json:"air_date"`
	Runtime int    `json:"runtime"`
}
