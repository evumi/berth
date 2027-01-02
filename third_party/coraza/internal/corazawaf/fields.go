// Added by Berth; not part of upstream Coraza.

package corazawaf

import (
	"fmt"
	"strings"
	"sync"

	"github.com/corazawaf/coraza/v3/types"
	"github.com/corazawaf/coraza/v3/types/variables"
)

// fieldSet is what one variable of a rule (a collection with its selector and exceptions) holds
// during a phase, raw and after each chain of transformations. Most rules look at the same few
// sets, so each is collected and transformed once in a phase, not once for every rule.
type fieldSet struct {
	values []types.MatchData
	chains []transformedFields
}

type transformedFields struct {
	id     int // Rule.transformationPrefixIDs
	args   []string
	failed bool // a transformation reported an error: the rule takes the usual way, which logs it
}

// The RULE collection is not filled: upstream writes the number, the severity and the expanded
// message of every rule it looks at, also of those that do not match. No rule of Berth reads them
// (wafengine.TestNoRuleReadsRULE), and it took a tenth of the time of an inspection.

// fixedDuringPhase are the collections no rule or action changes while a phase is evaluated.
func fixedDuringPhase(v variables.RuleVariable) bool {
	switch v {
	case variables.Args, variables.ArgsGet, variables.ArgsPost, variables.ArgsNames, variables.ArgsGetNames, variables.ArgsPostNames,
		variables.RequestCookies, variables.RequestCookiesNames, variables.RequestHeaders, variables.RequestHeadersNames:
		return true
	}
	return false
}

var (
	fieldSetIDs   = map[string]int{}
	fieldSetIDsMu sync.Mutex
)

// fieldSetID names what v selects: equal for equal selections, 0 for what must be read every time.
func fieldSetID(v ruleVariableParams) int {
	if v.Count || !fixedDuringPhase(v.Variable) {
		return 0
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d %q", v.Variable, v.KeyStr)
	if v.KeyRx != nil {
		fmt.Fprintf(&b, " rx %q", v.KeyRx.String())
	}
	for _, x := range v.Exceptions {
		fmt.Fprintf(&b, " not %q", x.KeyStr)
		if x.KeyRx != nil {
			fmt.Fprintf(&b, " rx %q", x.KeyRx.String())
		}
	}
	fieldSetIDsMu.Lock()
	defer fieldSetIDsMu.Unlock()
	id, ok := fieldSetIDs[b.String()]
	if !ok {
		id = len(fieldSetIDs) + 1
		fieldSetIDs[b.String()] = id
	}
	return id
}

// fields returns what v selects and, unless the rule has to do that itself (nil), each value after
// the transformations of r.
func (tx *Transaction) fields(r *Rule, v ruleVariableParams) ([]types.MatchData, []string) {
	s := tx.fieldSets[v.setID]
	if s == nil {
		s = &fieldSet{values: tx.GetField(v)}
		if tx.fieldSets == nil {
			tx.fieldSets = map[int]*fieldSet{}
		}
		tx.fieldSets[v.setID] = s
	}
	if r.MultiMatch {
		return s.values, nil
	}
	return s.values, s.transformed(r)
}

func (s *fieldSet) chain(id int) *transformedFields {
	for i := range s.chains {
		if s.chains[i].id == id {
			return &s.chains[i]
		}
	}
	return nil
}

func (s *fieldSet) transformed(r *Rule) []string {
	var done *transformedFields
	n := len(r.transformations)
	for ; n > 0; n-- {
		if done = s.chain(r.transformationPrefixIDs[n-1]); done != nil {
			break
		}
	}
	if done == nil {
		if done = s.chain(0); done == nil {
			raw := make([]string, len(s.values))
			for i, v := range s.values {
				raw[i] = v.Value()
			}
			s.chains = append(s.chains, transformedFields{args: raw})
			done = &s.chains[len(s.chains)-1]
		}
	}
	args, failed := done.args, done.failed
	for ; n < len(r.transformations); n++ {
		next := make([]string, len(args))
		for i, a := range args {
			v, _, err := r.transformations[n].Function(a)
			if err != nil {
				v, failed = a, true
			}
			next[i] = v
		}
		args = next
		s.chains = append(s.chains, transformedFields{id: r.transformationPrefixIDs[n], args: args, failed: failed})
	}
	if failed {
		return nil
	}
	return args
}
