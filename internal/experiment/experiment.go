// Package experiment parses [EnvVar], which enables experiments as
// GOEXPERIMENT does for the go command. Generated code contains every
// experiment and enables it at startup.
package experiment

import (
	"fmt"
	"strings"
)

// EnvVar lists the enabled experiments, separated by commas.
const EnvVar = "DATAPAGES_EXPERIMENT"

// NameRouter is the experiment of [Set.Router].
const NameRouter = "router"

// Set holds the enabled experiments.
type Set struct {
	// Router matches requests with the generated router before [net/http.ServeMux].
	Router bool
}

// Parse parses the value of [EnvVar]. It ignores empty names and fails on unknown ones.
func Parse(list string) (Set, error) {
	var s Set
	for name := range strings.SplitSeq(list, ",") {
		switch strings.TrimSpace(name) {
		case "":
		case NameRouter:
			s.Router = true
		default:
			return Set{}, fmt.Errorf(
				"%s: unknown experiment %q, known: %s", EnvVar, name, NameRouter,
			)
		}
	}
	return s, nil
}

// String formats s as a value of [EnvVar].
func (s Set) String() string {
	if s.Router {
		return NameRouter
	}
	return ""
}
