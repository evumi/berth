package templates

import (
	"reflect"
	"sort"
	"strings"

	"github.com/evumi/berth/internal/panel/compose"
)

// redactPlanned is the dry run's view of a plan: every variable value that Compose
// interpolation put into the planned service (command, entrypoint, health command, ...) becomes a
// ${KEY} reference, so generated and supplied values never leave the panel except through the
// reveal endpoints. values holds every interpolated variable, database credentials included.
// A value shorter than 4 bytes is replaced only as a whole field or list element: a substring
// replace of "1" would corrupt the plan, and such a value is no secret worth a brute force.
func redactPlanned(in []*compose.Planned, values map[string]string) []*compose.Planned {
	keys := make([]string, 0, len(values))
	for k, v := range values {
		if v != "" {
			keys = append(keys, k)
		}
	}
	// Longest value first, so a value that contains another is replaced whole.
	sort.Slice(keys, func(a, b int) bool {
		if la, lb := len(values[keys[a]]), len(values[keys[b]]); la != lb {
			return la > lb
		}
		return keys[a] < keys[b]
	})
	scrub := func(s string) string {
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
	out := make([]*compose.Planned, len(in))
	for i, p := range in {
		c := *p // the unexported values are not serialized
		scrubValue(reflect.ValueOf(&c.Service).Elem(), scrub)
		out[i] = &c
	}
	return out
}

// scrubValue applies scrub to every string reachable from v (slices and maps are copied first,
// so the real plan the install writes is untouched).
func scrubValue(v reflect.Value, scrub func(string) string) {
	switch v.Kind() {
	case reflect.String:
		if v.CanSet() {
			v.SetString(scrub(v.String()))
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				scrubValue(v.Field(i), scrub)
			}
		}
	case reflect.Pointer:
		if !v.IsNil() {
			c := reflect.New(v.Type().Elem())
			c.Elem().Set(v.Elem())
			scrubValue(c.Elem(), scrub)
			if v.CanSet() {
				v.Set(c)
			}
		}
	case reflect.Slice:
		if v.IsNil() || !v.CanSet() {
			return
		}
		c := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		reflect.Copy(c, v)
		for i := 0; i < c.Len(); i++ {
			scrubValue(c.Index(i), scrub)
		}
		v.Set(c)
	case reflect.Map:
		if v.IsNil() || !v.CanSet() || v.Type().Key().Kind() != reflect.String {
			return
		}
		c := reflect.MakeMapWithSize(v.Type(), v.Len())
		for _, k := range v.MapKeys() {
			e := reflect.New(v.Type().Elem()).Elem()
			e.Set(v.MapIndex(k))
			scrubValue(e, scrub)
			c.SetMapIndex(k, e)
		}
		v.Set(c)
	}
}
