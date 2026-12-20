package fleet

import "time"

// HeardPerFrame bounds the laptops named in one telling.
const HeardPerFrame = 2000

// Payload is one telling to the core: the laptops whose state changed, whole,
// and the ones that reported the state the core already holds.
type Payload struct {
	Changed []State `json:"changed,omitempty"`
	Heard   []Heard `json:"heard,omitempty"`
}

// Heard is a laptop that reported the state the core was last told.
type Heard struct {
	Host string `json:"host"`
	At   int64  `json:"at"` // unix seconds
	Mark string `json:"mark,omitempty"`
}

// Verdict is what the decision model said of a change.
type Verdict struct {
	Attention bool   `json:"attention"`
	Reason    string `json:"reason,omitempty"`
	Summary   string `json:"summary,omitempty"`
	Model     string `json:"model,omitempty"`
}

// State is a laptop as the core is told it. From the core a laptop carries
// its mark and no parts.
type State struct {
	Host        string      `json:"host"`
	Description string      `json:"description,omitempty"`
	At          time.Time   `json:"at"`
	Parts       []StatePart `json:"parts"`
	Build       string      `json:"build,omitempty"`
	Mark        string      `json:"mark,omitempty"`
	Verdict     *Verdict    `json:"verdict,omitempty"`
}

// StatePart is one part with its last words.
type StatePart struct {
	Name  string `json:"name"`
	Kind  string `json:"kind,omitempty"`
	Ready bool   `json:"ready"`
	Note  string `json:"note,omitempty"`
}
