package compiler

import (
	"relay/ext/toolschema"
	"relay/internal/profile"
)

func builtinToolSet(name string) ([]profile.ToolDeclaration, error) {
	decls, err := toolschema.Set(name)
	if err != nil {
		return nil, err
	}
	out := make([]profile.ToolDeclaration, len(decls))
	for i, d := range decls {
		out[i] = profile.ToolDeclaration{
			Name:        d.Name,
			Description: d.Description,
			Parameters:  d.Parameters,
		}
	}
	return out, nil
}

func appendUniqueTools(dst, add []profile.ToolDeclaration) []profile.ToolDeclaration {
	seen := make(map[string]bool, len(dst))
	for _, t := range dst {
		seen[t.Name] = true
	}
	for _, t := range add {
		if !seen[t.Name] {
			seen[t.Name] = true
			dst = append(dst, t)
		}
	}
	return dst
}
