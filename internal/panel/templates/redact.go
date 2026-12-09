package templates

import (
	"errors"
	"sort"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/compose"
)

// newScrubber returns a function that replaces every variable value from values with a ${KEY}
// reference (longest value first so a value containing another is replaced whole). Values
// shorter than 4 bytes are replaced only when equal to the entire string so small numbers or
// flags do not corrupt unrelated text.
func newScrubber(values map[string]string) func(string) string {
	keys := make([]string, 0, len(values))
	for k, v := range values {
		if v != "" {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(a, b int) bool {
		if la, lb := len(values[keys[a]]), len(values[keys[b]]); la != lb {
			return la > lb
		}
		return keys[a] < keys[b]
	})
	return func(s string) string {
		for _, k := range keys {
			v := values[k]
			if len(v) < 4 {
				if s == v {
					return "${" + k + "}"
				}
				continue
			}
			s = strings.ReplaceAll(s, v, "${"+k+"}")
		}
		return s
	}
}

func redactText(s string, values map[string]string) string {
	return newScrubber(values)(s)
}

func redactSlice(in []string, scrub func(string) string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = scrub(s)
	}
	return out
}

// redactPlanned is the dry run's view of a plan: only the fields Compose interpolation can
// populate (command, entrypoint, user, image, health path/command, and config file paths) are
// cloned and scrubbed so generated and supplied values never leave the panel except through the
// reveal endpoints, while structural fields like Strategy, Kind and Volumes[].Name are never
// corrupted if a variable happens to equal "recreate", "http" or "data".
func redactPlanned(in []*compose.Planned, values map[string]string) []*compose.Planned {
	scrub := newScrubber(values)
	out := make([]*compose.Planned, len(in))
	for i, p := range in {
		c := *p // the unexported values are not serialized
		c.Service.Command = redactSlice(c.Service.Command, scrub)
		c.Service.Entrypoint = redactSlice(c.Service.Entrypoint, scrub)
		c.Service.User = scrub(c.Service.User)
		c.Service.Source.Image = scrub(c.Service.Source.Image)
		c.Service.Health.Path = scrub(c.Service.Health.Path)
		c.Service.Health.Command = redactSlice(c.Service.Health.Command, scrub)
		if len(c.Files) > 0 {
			files := make([]compose.PlannedFile, len(c.Files))
			for j, f := range c.Files {
				f.Path = scrub(f.Path)
				files[j] = f
			}
			c.Files = files
		}
		out[i] = &c
	}
	return out
}

// redactWarnings returns a copy of ws with variable values scrubbed from each warning's key and
// message so interpolated secrets never leak through compose import warnings.
func redactWarnings(ws []compose.Warning, values map[string]string) []compose.Warning {
	if len(ws) == 0 {
		return ws
	}
	scrub := newScrubber(values)
	out := make([]compose.Warning, len(ws))
	for i, w := range ws {
		w.Key = scrub(w.Key)
		w.Message = scrub(w.Message)
		out[i] = w
	}
	return out
}

type redactedSentinelError struct {
	msg      string
	sentinel error
}

func (e *redactedSentinelError) Error() string { return e.msg }
func (e *redactedSentinelError) Unwrap() error { return e.sentinel }

// redactError scrubs interpolated variable values from errors returned by compose parsing or
// validation while preserving typed errors (*compose.Error, *InputError) and core sentinels so
// HTTP status mapping is unaffected and the raw secret-bearing error cannot be unwrapped.
func redactError(err error, values map[string]string) error {
	if err == nil {
		return nil
	}
	scrub := newScrubber(values)
	var ce *compose.Error
	if errors.As(err, &ce) {
		probs := make([]compose.Problem, len(ce.Problems))
		for i, p := range ce.Problems {
			probs[i] = compose.Problem{Service: p.Service, Message: scrub(p.Message)}
		}
		return &compose.Error{Problems: probs}
	}
	var ie *InputError
	if errors.As(err, &ie) {
		return &InputError{Field: ie.Field, Msg: scrub(ie.Msg)}
	}
	msg := scrub(err.Error())
	for _, sentinel := range []error{core.ErrInvalid, core.ErrConflict, core.ErrNotFound} {
		if errors.Is(err, sentinel) {
			return &redactedSentinelError{msg: msg, sentinel: sentinel}
		}
	}
	return errors.New(msg)
}
