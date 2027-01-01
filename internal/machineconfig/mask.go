// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package machineconfig

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// Redact removes what Talos's schema calls a secret. A configuration also holds
// places that are free text: files, environment variables, manifests, process
// arguments, registry URLs. What an operator puts there is as often a password
// or a token as not, and no schema says which.
//
// Mask is the second, stricter step for the readers who are not given the
// cluster's credentials anyway: everybody below Admin, and whoever a support
// bundle is handed to. It hides those places whole, because there is no way to
// tell a harmless value in them from a secret one.

// maskedKeys are the keys under which everything is hidden. Compared in lower
// case.
var maskedKeys = map[string]bool{
	// Free text and free-form structures.
	"args": true, "auditpolicy": true, "backendextraconfig": true,
	"baseruntimespecoverrides": true, "command": true, "config": true,
	"configuration": true, "content": true, "contents": true,
	"credentialproviderconfig": true, "env": true, "environment": true,
	"extraargs": true, "extraconfig": true, "extramanifestheaders": true,
	"headers": true, "kubeconfig": true, "kubenetworkpoliciesargs": true,
	"manifest": true, "metadata": true, "networkconfig": true,
	"overrides": true, "params": true, "pod": true, "pods": true,
	"userdata": true, "variables": true, "webhook": true,

	// Fields that are secrets by their name, in case one is not in the schema's
	// own list.
	"auth": true, "key": true,
}

// secretName matches the names of fields that hold a secret.
var secretName = regexp.MustCompile(`(?i)token|secret|passphrase|password|credential|privatekey|presharedkey`)

// secretAssignment matches `name=value` where the name says the value is secret,
// as in a kernel argument or a mount option.
var secretAssignment = regexp.MustCompile(`(?i)(token|secret|passw(or)?d|passphrase|api[-_]?key)=`)

// credentialURL matches a URL that carries a user, or a query string.
var credentialURL = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://([^/\s]*@|[^\s]*\?)`)

func maskedKey(key string) bool {
	return maskedKeys[strings.ToLower(key)] || secretName.MatchString(key)
}

func secretValue(v string) bool {
	if credentialURL.MatchString(v) || secretAssignment.MatchString(v) {
		return true
	}
	// A PEM private key in base64, which is how Talos writes keys.
	if strings.HasPrefix(v, "LS0tLS1CRUdJTi") {
		decoded, err := base64.StdEncoding.DecodeString(v)
		return err != nil || bytes.Contains(decoded, []byte("PRIVATE KEY"))
	}
	return false
}

// RedactStrict is Redact followed by Mask.
func RedactStrict(raw []byte) ([]byte, error) {
	redacted, err := Redact(raw)
	if err != nil {
		return nil, err
	}
	return Mask(redacted)
}

// Mask hides the free-text places of a redacted configuration or of a patch.
// Like Redact it returns nothing for what it cannot read.
func Mask(text []byte) ([]byte, error) {
	docs, err := splitDocuments(text)
	if err != nil {
		// The parser's own message is left out: it quotes the input.
		return nil, fmt.Errorf("machineconfig: the text did not parse, so none of it is shown")
	}
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(4)
	for _, d := range docs {
		maskNode(d.node, false)
		if err := enc.Encode(d.node); err != nil {
			return nil, fmt.Errorf("machineconfig: encode the masked configuration: %w", err)
		}
	}
	if len(docs) == 0 {
		return []byte{}, nil
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("machineconfig: encode the masked configuration: %w", err)
	}
	return sweepPrivateKeys(out.Bytes())
}

// maskNode hides, in place, every scalar below a masked key and every value
// that gives itself away.
func maskNode(n *yaml.Node, hide bool) {
	switch n.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			maskNode(n.Content[i+1], hide || maskedKey(n.Content[i].Value))
		}
	case yaml.ScalarNode:
		if n.Tag == "!!null" || n.Value == "" {
			return
		}
		if hide || secretValue(n.Value) {
			n.Tag, n.Value, n.Style = "!!str", RedactedMarker, 0
		}
	case yaml.AliasNode:
		// The anchored node is masked where it stands; an alias of one outside
		// a masked place would repeat it here.
		if hide {
			n.Kind, n.Tag, n.Value, n.Alias = yaml.ScalarNode, "!!str", RedactedMarker, nil
		}
	default:
		for _, c := range n.Content {
			maskNode(c, hide)
		}
	}
}

// keyInRendering finds a masked key in a rendered value, for the lists of a
// diff, which are not YAML any more.
var keyInRendering = regexp.MustCompile(`([A-Za-z0-9_$-]+):(\s|$)`)

// MaskDiff is Mask for the values a diff carries. The paths and the kinds of
// change stay: that something changed is not the secret.
func MaskDiff(d Diff) Diff {
	changes := make([]Change, len(d.Changes))
	for i, c := range d.Changes {
		hidden := false
		for _, segment := range strings.Split(c.Path, ".") {
			if maskedKey(segment) {
				hidden = true
			}
		}
		// A list is rendered as its entries joined by commas.
		isList := c.Kind == ChangeListGrew || c.LenBefore > 0 || c.LenAfter > 0
		mask := func(v string) string {
			switch {
			case v == "":
				return ""
			case hidden:
				return RedactedMarker
			case isList:
				if secretValue(v) {
					return RedactedMarker
				}
				for _, m := range keyInRendering.FindAllStringSubmatch(v, -1) {
					if maskedKey(m[1]) {
						return RedactedMarker
					}
				}
				return v
			}
			var node yaml.Node
			if err := yaml.Unmarshal([]byte(v), &node); err != nil {
				return RedactedMarker
			}
			maskNode(&node, false)
			out, err := yaml.Marshal(&node)
			if err != nil {
				return RedactedMarker
			}
			return strings.TrimRight(string(out), "\n")
		}
		c.Before, c.After = mask(c.Before), mask(c.After)
		if c.Duplicates != nil {
			duplicates := make([]string, len(c.Duplicates))
			for j, v := range c.Duplicates {
				duplicates[j] = mask(v)
			}
			c.Duplicates = duplicates
		}
		changes[i] = c
	}
	d.Changes = changes
	return d
}

// Masked is the view as somebody below Admin reads it.
func (v View) Masked() (View, error) {
	raw, err := Mask([]byte(v.Raw))
	if err != nil {
		return View{}, err
	}
	rendered, err := Mask([]byte(v.Rendered))
	if err != nil {
		return View{}, err
	}
	v.Raw, v.Rendered = string(raw), string(rendered)
	return v, nil
}

// Masked is the plan as somebody below Admin reads it.
func (p Preview) Masked() (Preview, error) {
	result, err := Mask([]byte(p.Result))
	if err != nil {
		return Preview{}, err
	}
	p.Result, p.Diff = string(result), MaskDiff(p.Diff)
	// The validator quotes what it objects to.
	messages := make([]string, len(p.Validation))
	for i, m := range p.Validation {
		if secretValue(m) {
			m = RedactedMarker
		}
		messages[i] = m
	}
	p.Validation = messages
	return p, nil
}

// MaskPatch is a stored patch as somebody below Admin reads it. A body that
// cannot be read is hidden as a whole.
func MaskPatch(body string) string {
	out, err := Mask([]byte(body))
	if err != nil {
		return RedactedMarker
	}
	return string(out)
}
