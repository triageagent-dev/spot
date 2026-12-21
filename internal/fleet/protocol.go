package fleet

import "time"

// Payload is the laptops whose state changed since the last turn, whole.
type Payload struct {
	Changed []State `json:"changed,omitempty"`
}

// Verdict is what the decision model said of a change.
type Verdict struct {
	Attention bool   `json:"attention"`
	Reason    string `json:"reason,omitempty"`
	Summary   string `json:"summary,omitempty"`
	Model     string `json:"model,omitempty"`
}

// State is a laptop whose state changed, whole.
type State struct {
	Host        string      `json:"host"`
	Description string      `json:"description,omitempty"`
	At          time.Time   `json:"at"`
	Parts       []StatePart `json:"parts"`
	Build       string      `json:"build,omitempty"`
	Mark        string      `json:"mark,omitempty"`
	Verdict     *Verdict    `json:"verdict,omitempty"`
	// Forecast is set when this is a laptop's warning of itself and not a
	// change of its parts.
	Forecast *Warning `json:"forecast,omitempty"`
	// Recovered is set when every part is ready again after one was not.
	Recovered bool `json:"-"`
}

// StatePart is one part with its last words.
type StatePart struct {
	Name  string `json:"name"`
	Kind  string `json:"kind,omitempty"`
	Ready bool   `json:"ready"`
	Note  string `json:"note,omitempty"`
}
