// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package audit

import "strings"

// Target is what a request's path says it acts on.
type Target struct {
	ClusterID string
	MachineID string

	// Params are the path values that have no column of their own, keyed
	// "path_..." and written by the server like request_id.
	Params map[string]string
}

// pathNames says what a bare {id} names, by the segment before it.
var pathNames = map[string]string{
	"jobs":            "job",
	"schematics":      "schematic",
	"patches":         "patch",
	"wall-links":      "wall_link",
	"machine-classes": "machine_class",
}

// TargetFromPath reads the target out of a route's pattern and its path values.
//
// The URL is not kept, so without this a record of a reboot, a reset or a
// download says that it happened and not to what. It is taken from the path and
// never from the body, which the caller chooses independently of what the route
// then acts on. Account routes are left to AccountFromPath.
func TargetFromPath(pattern string, pathValue func(string) string) Target {
	var t Target
	if _, path, ok := strings.Cut(pattern, " "); ok {
		pattern = path
	}
	previous := ""
	for _, segment := range strings.Split(pattern, "/") {
		name, wildcard := strings.CutPrefix(segment, "{")
		before := previous
		previous = segment
		if !wildcard {
			continue
		}
		name = strings.TrimSuffix(strings.TrimSuffix(name, "}"), "...")
		value := capLength(pathValue(name))
		if value == "" {
			continue
		}
		switch {
		case name == "cluster" || (name == "id" && before == "clusters"):
			t.ClusterID = value
		case name == "id" && before == "machines":
			t.MachineID = value
		case name == "id" && (before == "users" || before == "service-accounts"):
		default:
			if name == "id" && pathNames[before] != "" {
				name = pathNames[before]
			}
			if t.Params == nil {
				t.Params = map[string]string{}
			}
			t.Params["path_"+name] = value
		}
	}
	return t
}
