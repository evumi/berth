package cli

import (
	"encoding/json"
	"flag"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"github.com/evumi/berth/cli/catalog"
)

// Every command builds the same request from flags as from Args holding the same values, so a
// tool client and the CLI cannot drift apart.
func TestFlagsAndArgsBuildTheSameRequest(t *testing.T) {
	for _, k := range []string{"BERTH_ORG", "BERTH_PROJECT", "BERTH_SERVICE", "BERTH_ENV"} {
		t.Setenv(k, "")
	}
	dataFile := filepath.Join(t.TempDir(), "data.json")
	if err := os.WriteFile(dataFile, []byte(`{"extra":"x","files":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	built := 0
	for _, s := range getSpecs() {
		for _, withData := range []bool{false, true} {
			var flags []string
			args := catalog.Args{}
			hasData := false
			for _, p := range s.cmd.Params {
				if _, done := args[p.Name]; done && p.In != catalog.InData {
					continue
				}
				switch {
				case p.In == catalog.InData:
					hasData = true
					if withData {
						flags = append(flags, "--data-file", dataFile)
						args[catalog.DataParam] = map[string]any{"extra": "x", "files": []any{}}
					}
				case p.File:
				case p.In == catalog.InPath:
					flags = append(flags, "--"+p.Name, "id_"+strconv.Itoa(len(flags)))
					args[p.Name] = flags[len(flags)-1]
				case p.Kind == catalog.KindInt:
					flags = append(flags, "--"+p.Name+"=3")
					args[p.Name] = float64(3)
				case p.Kind == catalog.KindBool:
					flags = append(flags, "--"+p.Name+"=true")
					args[p.Name] = true
				case p.Kind == catalog.KindJSON:
					flags = append(flags, "--"+p.Name, `{"a":[1,2]}`)
					args[p.Name] = map[string]any{"a": []any{float64(1), float64(2)}}
				case p.Kind == catalog.KindList:
					flags = append(flags, "--"+p.Name, "a, b")
					args[p.Name] = []any{"a", "b"}
				default:
					flags = append(flags, "--"+p.Name, sampleString(p.Name))
					args[p.Name] = sampleString(p.Name)
				}
			}
			if withData && !hasData {
				continue
			}
			fs := flag.NewFlagSet(s.name, flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			in := s.bind(fs)
			if err := fs.Parse(flags); err != nil {
				t.Fatalf("%s %v: %v", s.name, flags, err)
			}
			if s.out == outUpload {
				in.file = dataFile // the upload body is CLI-only
			}
			flagErr := in.resolve(fs)
			req, argErr := s.cmd.Build(args)
			if (flagErr == nil) != (argErr == nil) {
				t.Errorf("%s: flags err %v, args err %v", s.name, flagErr, argErr)
				continue
			}
			if flagErr != nil {
				if flagErr.Error() != argErr.Error() {
					t.Errorf("%s: flags err %q, args err %q", s.name, flagErr, argErr)
				}
				continue
			}
			built++
			if in.method != req.Method || in.url() != req.URL() {
				t.Errorf("%s: flags %s %s, args %s %s", s.name, in.method, in.url(), req.Method, req.URL())
			}
			if !sameJSON(in.body, req.Body) {
				t.Errorf("%s: flags body %s, args body %s", s.name, in.body, req.Body)
			}
		}
	}
	if built < 200 {
		t.Fatalf("only %d commands built a request; the samples are too strict", built)
	}
}

// sampleString passes the commands' own value checks where a free string would not.
func sampleString(name string) string {
	switch name {
	case "mode":
		return "redeploy"
	case "ref":
		return ""
	case "tls-issuer":
		return "platform"
	case "body":
		return `{"m":1}`
	}
	return "s_" + name
}

func sameJSON(a, b []byte) bool {
	if len(a) == 0 || len(b) == 0 {
		return len(a) == len(b)
	}
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}
