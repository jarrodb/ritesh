package tool

import (
	"fmt"
	"strconv"
	"strings"
)

// UsageError is argv the tool cannot take: exit 2, with the usage.
type UsageError struct{ Msg string }

func (e *UsageError) Error() string { return e.Msg }

func usageErr(format string, args ...any) error {
	return &UsageError{Msg: fmt.Sprintf(format, args...)}
}

// adapterFlags are the adapter's own, never fields of a tool's input.
type adapterFlags struct {
	help, json, jsonl bool
}

// parseArgv turns words into input as JSON values, by these rules:
//
//   - --name=v and --name v; -c5 and -c 5; booleans combine (-46).
//   - A boolean takes no value; --no-name sets it false.
//   - A slice repeats; a scalar given twice is an error.
//   - Positionals fill arg:"1", arg:"2", ... in order, then arg:"rest".
//     Flags may come between them; -- ends flags. A lone dash is a value,
//     and so is a dash and a digit (-1) unless the digit is a short flag
//     (-4, -6).
//   - singleDash: -name is --name (-connect x, -help), and there are no
//     clusters. A short flag is taken alone (-4); a dash and a digit is
//     otherwise a value.
func parseArgv(words []string, flags []Flag, singleDash bool) (map[string]any, adapterFlags, error) {
	var af adapterFlags
	byName := map[string]*Flag{}
	byShort := map[string]*Flag{}
	var positional []*Flag
	var rest *Flag
	for i := range flags {
		f := &flags[i]
		byName[f.Name] = f
		if f.Short != "" {
			byShort[f.Short] = f
		}
		switch f.Arg {
		case "":
		case "rest":
			rest = f
		default:
			n, _ := strconv.Atoi(f.Arg)
			for len(positional) < n {
				positional = append(positional, nil)
			}
			positional[n-1] = f
		}
	}

	vals := map[string]any{}
	set := func(f *Flag, text string) error {
		v, err := convert(f, text)
		if err != nil {
			return err
		}
		if f.Repeat {
			list, _ := vals[f.Name].([]any)
			vals[f.Name] = append(list, v)
			return nil
		}
		if _, dup := vals[f.Name]; dup {
			return usageErr("--%s given twice", f.Name)
		}
		vals[f.Name] = v
		return nil
	}

	// Bare words fill the positionals, then rest, in argv order, so rest
	// keeps the order of bare words and --rest values together.
	next := 0
	bare := func(a string) error {
		// Skip positionals a --name flag already set.
		for next < len(positional) && positional[next] != nil {
			if _, set := vals[positional[next].Name]; !set {
				break
			}
			next++
		}
		switch {
		case next < len(positional) && positional[next] != nil:
			next++
			return set(positional[next-1], a)
		case rest != nil:
			return set(rest, a)
		}
		return usageErr("unexpected argument %q", a)
	}
	flagsDone := false
	for i := 0; i < len(words); i++ {
		w := words[i]
		if singleDash && !flagsDone && len(w) > 1 && w[0] == '-' && w[1] != '-' && byShort[w[1:]] == nil {
			if isDigit(w[1]) {
				if err := bare(w); err != nil {
					return nil, af, err
				}
				continue
			}
			w = "-" + w
		}
		switch {
		case flagsDone || w == "-" || !strings.HasPrefix(w, "-") ||
			(len(w) > 1 && w[1] != '-' && isDigit(w[1]) && byShort[w[1:2]] == nil):
			if err := bare(w); err != nil {
				return nil, af, err
			}
		case w == "--":
			flagsDone = true
		case strings.HasPrefix(w, "--"):
			name, value, hasValue := strings.Cut(w[2:], "=")
			switch name {
			case "help", "json", "jsonl":
				if hasValue {
					return nil, af, usageErr("--%s takes no value", name)
				}
				switch name {
				case "help":
					af.help = true
				case "json":
					af.json = true
				default:
					af.jsonl = true
				}
				continue
			}
			f, ok := byName[name]
			if !ok {
				if neg, isNeg := strings.CutPrefix(name, "no-"); isNeg && !hasValue {
					if nf, ok := byName[neg]; ok && nf.Type == "boolean" && !nf.Repeat {
						if err := setBool(vals, nf, false); err != nil {
							return nil, af, err
						}
						continue
					}
				}
				return nil, af, usageErr("unknown flag --%s", name)
			}
			if f.Type == "boolean" && !f.Repeat {
				if hasValue {
					return nil, af, usageErr("--%s takes no value", name)
				}
				if err := setBool(vals, f, true); err != nil {
					return nil, af, err
				}
				continue
			}
			if !hasValue {
				if i+1 >= len(words) {
					return nil, af, usageErr("--%s needs a value", name)
				}
				i++
				value = words[i]
			}
			if err := set(f, value); err != nil {
				return nil, af, err
			}
		default: // -abc, -c5, -c 5
			letters := w[1:]
			for j := 0; j < len(letters); j++ {
				s := letters[j : j+1]
				if s == "h" && byShort["h"] == nil {
					af.help = true
					continue
				}
				f, ok := byShort[s]
				if !ok {
					return nil, af, usageErr("unknown flag -%s", s)
				}
				if f.Type == "boolean" && !f.Repeat {
					if err := setBool(vals, f, true); err != nil {
						return nil, af, err
					}
					continue
				}
				value := letters[j+1:]
				if value == "" {
					if i+1 >= len(words) {
						return nil, af, usageErr("-%s needs a value", s)
					}
					i++
					value = words[i]
				}
				if err := set(f, value); err != nil {
					return nil, af, err
				}
				break
			}
		}
	}

	return vals, af, nil
}

func setBool(vals map[string]any, f *Flag, v bool) error {
	if _, dup := vals[f.Name]; dup {
		return usageErr("--%s given twice", f.Name)
	}
	vals[f.Name] = v
	return nil
}

func convert(f *Flag, text string) (any, error) {
	switch f.Type {
	case "string":
		return text, nil
	case "integer":
		if f.Unsigned {
			n, err := strconv.ParseUint(text, 10, 64)
			if err != nil {
				return nil, usageErr("--%s takes a whole number from 0, not %q", f.Name, text)
			}
			return n, nil
		}
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return nil, usageErr("--%s takes a whole number, not %q", f.Name, text)
		}
		return n, nil
	case "number":
		n, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return nil, usageErr("--%s takes a number, not %q", f.Name, text)
		}
		return n, nil
	case "boolean":
		b, err := strconv.ParseBool(text)
		if err != nil {
			return nil, usageErr("--%s takes true or false, not %q", f.Name, text)
		}
		return b, nil
	}
	return nil, usageErr("--%s: unknown type %s", f.Name, f.Type)
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }
