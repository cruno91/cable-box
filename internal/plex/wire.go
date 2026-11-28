package plex

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
)

// Wire types mirror PMS JSON (Accept: application/json). Unknown fields are
// ignored. Numeric fields accept a JSON number or a numeric string, since PMS
// versions differ; anything else fails the decode.

type wireContainer struct {
	MediaContainer wireMC `json:"MediaContainer"`
}

type wireMC struct {
	Size              flexInt         `json:"size"`
	TotalSize         *flexInt        `json:"totalSize"`
	Offset            flexInt         `json:"offset"`
	MachineIdentifier string          `json:"machineIdentifier"`
	Version           string          `json:"version"`
	Directory         []wireDirectory `json:"Directory"`
	Metadata          []wireMetadata  `json:"Metadata"`
}

type wireDirectory struct {
	Key       flexString     `json:"key"`
	Type      string         `json:"type"`
	Title     string         `json:"title"`
	Agent     string         `json:"agent"`
	Scanner   string         `json:"scanner"`
	UUID      string         `json:"uuid"`
	ScannedAt flexInt        `json:"scannedAt"`
	Location  []wireLocation `json:"Location"`
}

type wireLocation struct {
	ID   flexInt `json:"id"`
	Path string  `json:"path"`
}

type wireMetadata struct {
	RatingKey             flexString  `json:"ratingKey"`
	Key                   string      `json:"key"`
	Type                  string      `json:"type"`
	GUID                  string      `json:"guid"`
	Title                 string      `json:"title"`
	TitleSort             string      `json:"titleSort"`
	Summary               string      `json:"summary"`
	ContentRating         string      `json:"contentRating"`
	Year                  flexInt     `json:"year"`
	OriginallyAvailableAt string      `json:"originallyAvailableAt"`
	Index                 *flexInt    `json:"index"`
	ParentIndex           *flexInt    `json:"parentIndex"`
	ParentRatingKey       flexString  `json:"parentRatingKey"`
	GrandparentRatingKey  flexString  `json:"grandparentRatingKey"`
	ParentTitle           string      `json:"parentTitle"`
	GrandparentTitle      string      `json:"grandparentTitle"`
	Duration              flexInt     `json:"duration"`
	LeafCount             flexInt     `json:"leafCount"`
	ChildCount            flexInt     `json:"childCount"`
	AddedAt               flexInt     `json:"addedAt"`
	UpdatedAt             flexInt     `json:"updatedAt"`
	Genre                 []wireTag   `json:"Genre"`
	Guids                 []wireGUID  `json:"Guid"`
	Media                 []wireMedia `json:"Media"`
}

type wireTag struct {
	Tag string `json:"tag"`
}

type wireGUID struct {
	ID string `json:"id"`
}

type wireMedia struct {
	ID              flexInt    `json:"id"`
	Duration        flexInt    `json:"duration"`
	Bitrate         flexInt    `json:"bitrate"`
	Width           flexInt    `json:"width"`
	Height          flexInt    `json:"height"`
	AspectRatio     flexFloat  `json:"aspectRatio"`
	AudioChannels   flexInt    `json:"audioChannels"`
	AudioCodec      string     `json:"audioCodec"`
	VideoCodec      string     `json:"videoCodec"`
	VideoResolution flexString `json:"videoResolution"`
	Container       string     `json:"container"`
	VideoFrameRate  string     `json:"videoFrameRate"`
	VideoProfile    string     `json:"videoProfile"`
	Part            []wirePart `json:"Part"`
}

type wirePart struct {
	ID        flexInt `json:"id"`
	Key       string  `json:"key"`
	Duration  flexInt `json:"duration"`
	File      string  `json:"file"`
	Size      flexInt `json:"size"`
	Container string  `json:"container"`
}

type flexInt int64

func (f *flexInt) UnmarshalJSON(b []byte) error {
	s, ok, err := scalar(b)
	if err != nil || !ok {
		return err
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return fmt.Errorf("not an integer: %.40q", s)
	}
	*f = flexInt(n)
	return nil
}

type flexFloat float64

func (f *flexFloat) UnmarshalJSON(b []byte) error {
	s, ok, err := scalar(b)
	if err != nil || !ok {
		return err
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return fmt.Errorf("not a number: %.40q", s)
	}
	*f = flexFloat(n)
	return nil
}

type flexString string

func (f *flexString) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*f = flexString(s)
		return nil
	}
	s, ok, err := scalar(b)
	if err != nil || !ok {
		return err
	}
	if _, err := strconv.ParseFloat(s, 64); err != nil {
		return fmt.Errorf("not a string or number: %.40q", s)
	}
	*f = flexString(s)
	return nil
}

// scalar returns the text of a JSON number or string. ok is false for null
// and for the empty string, which leave the target at its zero value.
func scalar(b []byte) (string, bool, error) {
	if string(b) == "null" {
		return "", false, nil
	}
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return "", false, err
		}
		return s, s != "", nil
	}
	if len(b) == 0 || !(b[0] == '-' || b[0] >= '0' && b[0] <= '9') {
		return "", false, fmt.Errorf("not a scalar: %.40q", b)
	}
	return string(b), true, nil
}
