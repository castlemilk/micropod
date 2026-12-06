package stream

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/docker/go-units"
)

// This file renders the engine's JSON progress messages as the docker CLI
// (Apache-2.0) renders them, for the same output; the code is Micropod's
// own re-implementation, checked against docker 29.10.1 by the
// conformance suite.

// Progress is a JSON message's progressDetail.
type Progress struct {
	Current int64  `json:"current,omitempty"`
	Total   int64  `json:"total,omitempty"`
	Units   string `json:"units,omitempty"`
}

// String is the progress bar docker draws, e.g.
// "[=====>            ]  1.2MB/3.4MB".
func (p *Progress) String(width int) string {
	if p == nil || (p.Current <= 0 && p.Total <= 0) {
		return ""
	}
	if p.Total <= 0 {
		switch p.Units {
		case "", "bytes":
			return fmt.Sprintf("%8v", units.HumanSize(float64(p.Current)))
		default:
			return fmt.Sprintf("%d %s", p.Current, p.Units)
		}
	}
	percentage := int(float64(p.Current)/float64(p.Total)*100) / 2
	if percentage > 50 {
		percentage = 50
	}
	bar := ""
	if width > 110 {
		pad := 50 - percentage
		if pad < 0 {
			pad = 0
		}
		bar = fmt.Sprintf("[%s>%s] ", strings.Repeat("=", percentage), strings.Repeat(" ", pad))
	}
	var numbers string
	switch p.Units {
	case "", "bytes":
		numbers = fmt.Sprintf("%8v/%v", units.HumanSize(float64(p.Current)), units.HumanSize(float64(p.Total)))
	default:
		numbers = fmt.Sprintf("%d/%d %s", p.Current, p.Total, p.Units)
	}
	return bar + numbers
}

// Message is one JSON message of a pull, push or load.
type Message struct {
	Stream   string    `json:"stream,omitempty"`
	Status   string    `json:"status,omitempty"`
	Progress *Progress `json:"progressDetail,omitempty"`
	// ProgressMessage is the engine's own rendering (deprecated).
	ProgressMessage string `json:"progress,omitempty"`
	ID              string `json:"id,omitempty"`
	From            string `json:"from,omitempty"`
	Error           *struct {
		Code    int    `json:"code,omitempty"`
		Message string `json:"message,omitempty"`
	} `json:"errorDetail,omitempty"`
	ErrorMessage string          `json:"error,omitempty"`
	Aux          json.RawMessage `json:"aux,omitempty"`
}

// Error is an error the engine sent in the message stream.
type Error struct {
	Code    int
	Message string
}

func (e *Error) Error() string { return e.Message }

// DisplayMessages renders a message stream as docker does: on a terminal,
// one line per layer redrawn in place with its progress bar; elsewhere one
// line per status change and no progress bars. It returns the first error
// message the engine sent.
func DisplayMessages(in io.Reader, out io.Writer, terminal bool, width int, aux func(json.RawMessage)) error {
	dec := json.NewDecoder(in)
	ids := map[string]int{}
	lines := 0
	for {
		var m Message
		if err := dec.Decode(&m); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		if m.Aux != nil && aux != nil {
			aux(m.Aux)
			continue
		}
		if m.Error != nil || m.ErrorMessage != "" {
			e := &Error{Message: m.ErrorMessage}
			if m.Error != nil {
				e.Code, e.Message = m.Error.Code, m.Error.Message
			}
			return e
		}
		progress := m.Progress.String(width)
		if !terminal {
			// No progress bars on a pipe: a message that has one is
			// dropped, as docker drops it.
			if progress != "" {
				continue
			}
			display(out, m, "", false)
			continue
		}
		diff := 0
		if m.ID != "" && (m.Progress != nil || m.ProgressMessage != "") {
			line, ok := ids[m.ID]
			if !ok {
				ids[m.ID] = lines
				line = lines
				lines++
				fmt.Fprint(out, "\n")
			}
			diff = lines - line
			// Up to the layer's line.
			fmt.Fprintf(out, "\x1b[%dA", diff)
		} else {
			ids = map[string]int{}
			lines = 0
		}
		fmt.Fprint(out, "\x1b[2K\r")
		display(out, m, progress, true)
		if diff > 0 {
			fmt.Fprintf(out, "\x1b[%dB", diff)
		}
	}
}

func display(out io.Writer, m Message, progress string, terminal bool) {
	if m.ID != "" {
		fmt.Fprintf(out, "%s: ", m.ID)
	}
	if m.From != "" {
		fmt.Fprintf(out, "(from %s) ", m.From)
	}
	endl := "\n"
	if terminal && m.Stream == "" && (m.Progress != nil || m.ProgressMessage != "") {
		endl = "\r"
	}
	switch {
	case terminal && progress != "":
		fmt.Fprintf(out, "%s %s%s", m.Status, progress, endl)
	case m.ProgressMessage != "":
		fmt.Fprintf(out, "%s %s%s", m.Status, m.ProgressMessage, endl)
	case m.Stream != "":
		fmt.Fprint(out, m.Stream)
	default:
		fmt.Fprintf(out, "%s%s", m.Status, endl)
	}
}
