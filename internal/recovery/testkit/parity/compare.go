//go:build parity

package parity

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

// stepOf is the part of a fact key before its last dot.
func stepOf(key string) string {
	if i := strings.LastIndex(key, "."); i >= 0 {
		return key[:i]
	}
	return key
}

func get(o *Obs, key string) string {
	if o == nil {
		return "-"
	}
	if v, ok := o.Get(key); ok {
		return v
	}
	return missing
}

func joinNote(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

// compare builds the report rows of one scenario. problems are failures: a
// divergence that is not declared, a declared one whose fake value changed, and
// a declared one that no longer exists (so the declaration cannot go stale and
// stop checking). notes are logged only.
func compare(sc Scenario, fake, aws *Obs) (rs []Row, problems, notes []string) {
	keys := []string{}
	seen := map[string]bool{}
	add := func(k string) {
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	for _, o := range []*Obs{fake, aws} {
		if o != nil {
			for _, f := range o.Facts {
				add(f.Key)
			}
		}
	}
	extra := []string{}
	for k := range sc.Expect {
		extra = append(extra, k)
	}
	for k := range sc.KnownFake {
		extra = append(extra, k)
	}
	sort.Strings(extra)
	for _, k := range extra {
		add(k)
	}
	problem := func(format string, a ...any) { problems = append(problems, sc.Name+": "+fmt.Sprintf(format, a...)) }

	for _, k := range keys {
		fv, av := get(fake, k), get(aws, k)
		e, hasExp := sc.Expect[k]
		kn, isKnown := sc.KnownFake[k]
		gap := (fv == missing || fv == "NOT_MODELED") && slices.Contains(sc.NotModeled, stepOf(k))
		if fv == "NOT_MODELED" && !slices.Contains(sc.NotModeled, stepOf(k)) {
			problem("%s: the fake does not model this call and step %q is not declared in NotModeled", k, stepOf(k))
		}
		r := Row{Scenario: sc.Name, Assumption: sc.Assumption, Key: k, Fake: fv, AWS: av}
		if hasExp {
			r.Expected, r.Unsure = e.Val, e.Unsure
		}
		if isKnown {
			r.Note = kn.Reason
			switch {
			case fv != kn.FakeVal:
				problem("%s: declared divergence says the fake gives %q but it gave %q (update KnownFake or fix the fake)", k, kn.FakeVal, fv)
			case aws != nil && fv == av:
				problem("%s: declared divergence no longer exists (fake and AWS agree on %q): delete it from KnownFake", k, fv)
			case aws == nil && hasExp && fv == e.Val:
				problem("%s: declared divergence no longer exists (fake gives the expected %q): delete it from KnownFake", k, fv)
			}
		}
		switch {
		case aws != nil:
			switch {
			case fv == av:
				r.Status = stSame
			case isKnown && fv == kn.FakeVal, gap:
				r.Status = stKnown
				if gap {
					r.Note = joinNote(r.Note, "el fake no modela esta llamada")
				}
			default:
				r.Status = stNew
				problem("%s: fake=%q aws=%q (new divergence: fix the fake of B1 or the code that assumed it)", k, fv, av)
			}
			if hasExp && av != e.Val {
				r.Note = joinNote(r.Note, fmt.Sprintf("AWS devolvio %q y el esperado documentado era %q: corregir la documentacion", av, e.Val))
			}
		default:
			r.Status = stNoAWS
			if sc.FakeOnly != "" {
				r.Status, r.Note = stFakeOnly, joinNote(r.Note, sc.FakeOnly)
			}
			if hasExp && fv != e.Val {
				r.Note = joinNote(r.Note, fmt.Sprintf("fake=%q, esperado=%q", fv, e.Val))
				switch {
				case isKnown && fv == kn.FakeVal, gap:
				case e.Unsure:
					notes = append(notes, fmt.Sprintf("%s %s: fake=%q differs from an unverified expectation %q", sc.Name, k, fv, e.Val))
				default:
					problem("%s: fake=%q but Lambda is documented to give %q (declare it in KnownFake or fix the fake)", k, fv, e.Val)
				}
			}
		}
		rs = append(rs, r)
	}
	for _, step := range sc.NotModeled {
		if v, ok := get(fake, step+".err"), fake != nil; ok && v != missing && v != "NOT_MODELED" {
			problem("step %s is declared NotModeled but the fake now models it (%s.err=%q): remove it from NotModeled and compare it for real", step, step, v)
		}
	}
	return rs, problems, notes
}
