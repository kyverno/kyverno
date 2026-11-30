package autogen

import (
	"bytes"
	"slices"
)

type Replacement struct {
	From string
	To   string
}

// Apply rewrites the configured field paths in the given data,
// replacing both the "object." and "oldObject." prefixes (including optional traversal ".?" and bracket selectors),
// while skipping CEL string literals.
func (r *Replacement) Apply(data []byte) []byte {
	roots := [][]byte{[]byte("object"), []byte("oldObject")}
	return rewriteField(data, roots, r.From, r.To)
}

// Apply sequentially applies a list of replacements to the given data.
func Apply(data []byte, replacements ...Replacement) []byte {
	for _, replacement := range replacements {
		data = replacement.Apply(data)
	}
	return data
}

// ApplyCEL sequentially applies a list of replacements to raw CEL strings,
// skipping replacements inside string literals.
func ApplyCEL(data []byte, replacements ...Replacement) []byte {
	for _, replacement := range replacements {
		data = replacement.Apply(data)
	}
	return data
}

// ApplyMutatingCEL applies pod-to-template expression conversions for MutatingPolicy.
// It is syntax-aware and skips CEL string literals, rewrites bracket and dot selectors
// for spec, metadata.labels, and metadata.annotations, and preserves controller metadata fields.
func ApplyMutatingCEL(data []byte, config string) []byte {
	specRepl, metaRepl := mutatingTemplatePaths(config)
	roots := [][]byte{[]byte("object"), []byte("oldObject"), []byte("Object")}
	return rewriteMutatingCEL(data, roots, specRepl, metaRepl)
}

// QualifyMutatingMetadataType rewrites the dynamic object type name of a
// metadata constructor - Object.metadata{...} - to the pod template's type name
// for config, e.g. Object.spec.template.metadata{...}. Only type names need
// this: ApplyMutatingCEL already rewrites the selector form
// Object.metadata.labels, but a constructor is followed by '{' rather than a
// selector, so it keeps its unwrapped name. The ApplyConfiguration compiler
// requires every nested constructor's type name to match its field path from
// the root, and metadata sits under spec.template (deeper for a CronJob) once
// the pod-shaped mutation is wrapped. Constructors of metadata's own
// sub-objects (e.g. Object.metadata.ownerReferences{...}) carry the same nested
// path and are qualified too; plain selectors are left to ApplyMutatingCEL.
func QualifyMutatingMetadataType(data []byte, config string) []byte {
	_, metaRepl := mutatingTemplatePaths(config)
	root := []byte("Object")
	return transformCEL(data, func(data []byte, i int) (int, []byte, bool) {
		if !bytes.HasPrefix(data[i:], root) || !isValidBoundary(data, i) {
			return 0, nil, false
		}
		// CEL permits whitespace and comments around the dot, so go through the
		// same selector scanner the rewrite paths use instead of matching the
		// literal "Object.metadata". Optional traversal is not a type name.
		selector, matched := scanDotSelector(data[i+len(root):], "metadata")
		if !matched || selector.optional {
			return 0, nil, false
		}
		after := data[i+len(root)+selector.length:]
		// A type name is only carried by a constructor, so require the selector
		// chain to end at a constructor body: Object.metadata{...}, and the
		// descendant constructors of metadata's sub-objects, e.g.
		// Object.metadata.ownerReferences{...}. Selector forms are left to
		// ApplyMutatingCEL. Comments and whitespace between a type name and its
		// brace are CEL trivia.
		if !isConstructorTypeName(after) {
			return 0, nil, false
		}
		// The qualified name replaces "Object.metadata", and the trivia the
		// author wrote around the dot is carried over so a comment between the
		// type name and its dot survives the rewrite.
		var repl bytes.Buffer
		repl.Write(root)
		repl.Write(selector.trivia)
		repl.WriteString(".")
		repl.WriteString(metaRepl)
		return len(root) + selector.length, repl.Bytes(), true
	})
}

// isConstructorTypeName reports whether data continues a constructor type name
// with a chain of field selectors that ends at a constructor body ('{').
func isConstructorTypeName(data []byte) bool {
	idx := skipCELTrivia(data, 0)
	for {
		if idx >= len(data) {
			return false
		}
		if data[idx] == '{' {
			return true
		}
		if data[idx] != '.' {
			return false
		}
		idx = skipCELTrivia(data, idx+1)
		start := idx
		for idx < len(data) && isIdentifierByte(data[idx]) {
			idx++
		}
		if idx == start {
			return false
		}
		idx = skipCELTrivia(data, idx)
	}
}

// skipCELTrivia returns the index of the first byte at or after idx that is
// neither whitespace nor part of a CEL comment.
func skipCELTrivia(data []byte, idx int) int {
	for idx < len(data) {
		switch {
		case isWhitespaceByte(data[idx]):
			idx++
		case bytes.HasPrefix(data[idx:], []byte("//")):
			newline := bytes.IndexByte(data[idx:], '\n')
			if newline < 0 {
				return len(data)
			}
			idx += newline + 1
		case bytes.HasPrefix(data[idx:], []byte("/*")):
			end := bytes.Index(data[idx+2:], []byte("*/"))
			if end < 0 {
				return len(data)
			}
			idx += 2 + end + 2
		default:
			return idx
		}
	}
	return idx
}

// mutatingTemplatePaths returns the workload pod template paths that a
// pod-shaped mutating expression is rewritten to for config.
func mutatingTemplatePaths(config string) (specRepl, metaRepl string) {
	if config == AutogenCronjobs {
		return "spec.jobTemplate.spec.template.spec", "spec.jobTemplate.spec.template.metadata"
	}
	return "spec.template.spec", "spec.template.metadata"
}

// rewriteField replaces occurrences of `roots` + `fromField` with `roots` + `toField`.
// It preserves protected metadata fields (.name, .namespace) and already rewritten spec paths (.template, .jobTemplate).
func rewriteField(data []byte, roots [][]byte, fromField, toField string) []byte {
	return transformCEL(data, func(data []byte, i int) (int, []byte, bool) {
		root, ok := matchRoot(data, i, roots)
		if !ok {
			return 0, nil, false
		}
		rest := data[i+len(root):]
		selector, matched := scanFieldSelector(rest, fromField)
		if !matched {
			return 0, nil, false
		}
		after := rest[selector.length:]
		if fromField == "metadata" && isProtectedMetadata(after) {
			return len(root) + selector.length, data[i : i+len(root)+selector.length], true
		}
		if fromField == "spec" && isAlreadyRewrittenSpec(after) {
			return len(root) + selector.length, data[i : i+len(root)+selector.length], true
		}
		var repl bytes.Buffer
		repl.Write(root)
		repl.Write(selector.trivia)
		if selector.optional {
			repl.WriteString(".?")
		} else {
			repl.WriteString(".")
		}
		repl.WriteString(toField)
		return len(root) + selector.length, repl.Bytes(), true
	})
}

// rewriteMutatingCEL performs mutating policy pod-to-template rewrites:
//  1. metadata.labels and metadata.annotations -> spec.template.metadata.labels/annotations
//  2. spec -> spec.template.spec
func rewriteMutatingCEL(data []byte, roots [][]byte, specRepl, metaRepl string) []byte {
	return transformCEL(data, func(data []byte, i int) (int, []byte, bool) {
		root, ok := matchRoot(data, i, roots)
		if !ok {
			return 0, nil, false
		}
		rest := data[i+len(root):]

		// 1. Check for metadata.labels or metadata.annotations
		if meta, okMeta := scanFieldSelector(rest, "metadata"); okMeta {
			afterMeta := rest[meta.length:]
			sub, okSub := scanFieldSelector(afterMeta, "labels")
			subName := "labels"
			if !okSub {
				sub, okSub = scanFieldSelector(afterMeta, "annotations")
				subName = "annotations"
			}
			if okSub {
				var repl bytes.Buffer
				repl.Write(root)
				repl.Write(meta.trivia)
				if meta.optional {
					repl.WriteString(".?")
				} else {
					repl.WriteString(".")
				}
				repl.WriteString(metaRepl)
				repl.Write(sub.trivia)
				if sub.optional {
					repl.WriteString(".?")
				} else {
					repl.WriteString(".")
				}
				repl.WriteString(subName)
				return len(root) + meta.length + sub.length, repl.Bytes(), true
			}
		}

		// 2. Check for spec
		if spec, okSpec := scanFieldSelector(rest, "spec"); okSpec {
			afterSpec := rest[spec.length:]
			if isAlreadyRewrittenSpec(afterSpec) {
				return len(root) + spec.length, data[i : i+len(root)+spec.length], true
			}
			var repl bytes.Buffer
			repl.Write(root)
			repl.Write(spec.trivia)
			if spec.optional {
				repl.WriteString(".?")
			} else {
				repl.WriteString(".")
			}
			repl.WriteString(specRepl)
			return len(root) + spec.length, repl.Bytes(), true
		}

		return 0, nil, false
	})
}

// transformCEL scans through data, skipping CEL comments and string literals,
// and invokes transform at valid token boundaries.
func transformCEL(data []byte, transform func(data []byte, i int) (int, []byte, bool)) []byte {
	size := len(data)
	var buf bytes.Buffer
	buf.Grow(size)

	inString := false
	var stringQuote string
	escaped := false

	for i := 0; i < len(data); {
		if !inString {
			// Skip CEL single-line comments
			if bytes.HasPrefix(data[i:], []byte("//")) {
				newlineIdx := bytes.IndexByte(data[i:], '\n')
				if newlineIdx == -1 {
					buf.Write(data[i:])
					break
				}
				buf.Write(data[i : i+newlineIdx+1])
				i += newlineIdx + 1
				continue
			}

			// Skip CEL block comments (/* ... */)
			if bytes.HasPrefix(data[i:], []byte("/*")) {
				endCommentIdx := bytes.Index(data[i+2:], []byte("*/"))
				if endCommentIdx == -1 {
					buf.Write(data[i:])
					break
				}
				buf.Write(data[i : i+2+endCommentIdx+2])
				i += 2 + endCommentIdx + 2
				continue
			}

			// Try transformation at current position
			if advance, repl, ok := transform(data, i); ok {
				buf.Write(repl)
				i += advance
				continue
			}

			// Check for string start (check raw triple quotes before raw single quotes)
			if bytes.HasPrefix(data[i:], []byte("r'''")) || bytes.HasPrefix(data[i:], []byte("R'''")) {
				inString = true
				stringQuote = "r'''"
				buf.Write(data[i : i+4])
				i += 4
				continue
			} else if bytes.HasPrefix(data[i:], []byte("r\"\"\"")) || bytes.HasPrefix(data[i:], []byte("R\"\"\"")) {
				inString = true
				stringQuote = "r\"\"\""
				buf.Write(data[i : i+4])
				i += 4
				continue
			} else if bytes.HasPrefix(data[i:], []byte("'''")) {
				inString = true
				stringQuote = "'''"
				buf.Write(data[i : i+3])
				i += 3
				continue
			} else if bytes.HasPrefix(data[i:], []byte("\"\"\"")) {
				inString = true
				stringQuote = "\"\"\""
				buf.Write(data[i : i+3])
				i += 3
				continue
			} else if bytes.HasPrefix(data[i:], []byte("r'")) || bytes.HasPrefix(data[i:], []byte("R'")) {
				inString = true
				stringQuote = "r'"
				buf.Write(data[i : i+2])
				i += 2
				continue
			} else if bytes.HasPrefix(data[i:], []byte("r\"")) || bytes.HasPrefix(data[i:], []byte("R\"")) {
				inString = true
				stringQuote = "r\""
				buf.Write(data[i : i+2])
				i += 2
				continue
			} else if data[i] == '\'' {
				inString = true
				stringQuote = "'"
				buf.WriteByte(data[i])
				i++
				continue
			} else if data[i] == '"' {
				inString = true
				stringQuote = "\""
				buf.WriteByte(data[i])
				i++
				continue
			} else if data[i] == '`' {
				inString = true
				stringQuote = "`"
				buf.WriteByte(data[i])
				i++
				continue
			}
		} else {
			// Inside string literal
			if !escaped {
				if (stringQuote == "r'''" || stringQuote == "'''") && bytes.HasPrefix(data[i:], []byte("'''")) {
					inString = false
					buf.Write(data[i : i+3])
					i += 3
					continue
				} else if (stringQuote == "r\"\"\"" || stringQuote == "\"\"\"") && bytes.HasPrefix(data[i:], []byte("\"\"\"")) {
					inString = false
					buf.Write(data[i : i+3])
					i += 3
					continue
				} else if (stringQuote == "r'" || stringQuote == "'") && data[i] == '\'' {
					inString = false
				} else if (stringQuote == "r\"" || stringQuote == "\"") && data[i] == '"' {
					inString = false
				} else if stringQuote == "`" && data[i] == '`' {
					inString = false
				}
			}
			if data[i] == '\\' && stringQuote != "r'" && stringQuote != "r\"" && stringQuote != "r'''" && stringQuote != "r\"\"\"" && stringQuote != "`" {
				escaped = !escaped
			} else {
				escaped = false
			}
		}

		buf.WriteByte(data[i])
		i++
	}
	return buf.Bytes()
}

// matchRoot checks whether data[i:] begins with one of roots at a valid root boundary.
func matchRoot(data []byte, i int, roots [][]byte) ([]byte, bool) {
	if !isValidBoundary(data, i) {
		return nil, false
	}
	for _, root := range roots {
		if bytes.HasPrefix(data[i:], root) {
			after := i + len(root)
			if after == len(data) || !isIdentifierByte(data[after]) {
				return root, true
			}
		}
	}
	return nil, false
}

// scanFieldSelector reports whether data begins with a dot or bracket selector for fieldName.
// It tolerates optional traversal (.? or [?...]), arbitrary whitespace and, for a
// dot selector, CEL comments.
func scanFieldSelector(data []byte, field string) (selectorMatch, bool) {
	if selector, ok := scanDotSelector(data, field); ok {
		return selector, true
	}
	if n, opt, ok := scanBracketSelector(data, field); ok {
		return selectorMatch{length: n, optional: opt}, true
	}
	return selectorMatch{}, false
}

// selectorMatch describes a matched field selector: how many bytes it spans,
// whether it uses optional traversal, and the CEL trivia (whitespace and
// comments) found inside it. Callers re-emit the trivia when they rewrite a
// selector, so commenting a selector does not change how it is classified and
// does not drop the author's comments.
type selectorMatch struct {
	length   int
	optional bool
	trivia   []byte
}

// scanDotSelector checks if data starts with "." or ".?" followed by fieldName.
// CEL treats whitespace and comments as trivia, so both are skipped on either
// side of the dot and of the optional marker: a comment between a root and its
// selector must not hide the selector. The scan ensures fieldName ends on a
// non-identifier boundary.
func scanDotSelector(data []byte, field string) (selectorMatch, bool) {
	dot := skipCELTrivia(data, 0)
	if dot >= len(data) || data[dot] != '.' {
		return selectorMatch{}, false
	}
	var trivia bytes.Buffer
	trivia.Write(data[:dot])

	cursor := dot + 1 // just past '.'
	optional := false
	name := skipCELTrivia(data, cursor)
	if name < len(data) && data[name] == '?' {
		optional = true
		trivia.Write(data[cursor:name])
		cursor = name + 1
		name = skipCELTrivia(data, cursor)
	}
	trivia.Write(data[cursor:name])

	if len(data)-name < len(field) || !bytes.Equal(data[name:name+len(field)], []byte(field)) {
		return selectorMatch{}, false
	}
	end := name + len(field)
	if end < len(data) && isIdentifierByte(data[end]) {
		return selectorMatch{}, false
	}
	return selectorMatch{length: end, optional: optional, trivia: selectorTrivia(trivia.Bytes())}, true
}

// selectorTrivia returns the trivia a rewrite re-emits: nothing when the author
// only separated the selector with whitespace, which keeps a rewrite from
// reformatting an expression it does not have to touch, and the original text
// when a comment is present, so the comment and the line breaks that keep a line
// comment a comment are carried over.
func selectorTrivia(trivia []byte) []byte {
	for _, b := range trivia {
		if !isWhitespaceByte(b) {
			return trivia
		}
	}
	return nil
}

// scanBracketSelector checks if data starts with bracket access for fieldName:
//
//	[whitespace] [?] [whitespace] quote fieldName quote [whitespace] ]
//
// It tolerates arbitrary whitespace and supports single ('...'), double ("..."),
// JSON-escaped (\"...\"), and raw (r'...', r"...") quotes.
func scanBracketSelector(data []byte, field string) (int, bool, bool) {
	if len(data) == 0 {
		return 0, false, false
	}
	idx := 0
	for idx < len(data) && isWhitespaceByte(data[idx]) {
		idx++
	}
	if idx >= len(data) || data[idx] != '[' {
		return 0, false, false
	}
	idx++ // consume '['

	for idx < len(data) && isWhitespaceByte(data[idx]) {
		idx++
	}
	isOptional := false
	if idx < len(data) && data[idx] == '?' {
		isOptional = true
		idx++
	}
	for idx < len(data) && isWhitespaceByte(data[idx]) {
		idx++
	}
	if idx >= len(data) {
		return 0, false, false
	}

	var quote []byte
	if data[idx] == '\'' {
		quote = []byte("'")
		idx++
	} else if data[idx] == '"' {
		quote = []byte("\"")
		idx++
	} else if bytes.HasPrefix(data[idx:], []byte(`\"`)) {
		quote = []byte(`\"`)
		idx += 2
	} else if (data[idx] == 'r' || data[idx] == 'R') && idx+1 < len(data) {
		if data[idx+1] == '\'' {
			quote = []byte("'")
			idx += 2
		} else if data[idx+1] == '"' {
			quote = []byte("\"")
			idx += 2
		} else {
			return 0, false, false
		}
	} else {
		return 0, false, false
	}

	if len(data[idx:]) < len(field) || !bytes.Equal(data[idx:idx+len(field)], []byte(field)) {
		return 0, false, false
	}
	idx += len(field)

	if !bytes.HasPrefix(data[idx:], quote) {
		return 0, false, false
	}
	idx += len(quote)

	for idx < len(data) && isWhitespaceByte(data[idx]) {
		idx++
	}
	if idx >= len(data) || data[idx] != ']' {
		return 0, false, false
	}
	idx++ // consume ']'

	return idx, isOptional, true
}

// isProtectedMetadata reports whether rest begins with a selector for a protected field
// ('name' or 'namespace'), tolerating optional '?' and arbitrary whitespace.
func isProtectedMetadata(rest []byte) bool {
	if _, ok := scanFieldSelector(rest, "name"); ok {
		return true
	}
	if _, ok := scanFieldSelector(rest, "namespace"); ok {
		return true
	}
	return false
}

// isAlreadyRewrittenSpec reports whether rest begins with .template or .jobTemplate,
// preventing redundant double-rewriting on spec paths.
func isAlreadyRewrittenSpec(rest []byte) bool {
	if _, ok := scanFieldSelector(rest, "template"); ok {
		return true
	}
	if _, ok := scanFieldSelector(rest, "jobTemplate"); ok {
		return true
	}
	return false
}

// isValidBoundary reports whether data[i:] starts at a valid CEL root boundary.
// It ensures that `object` or `oldObject` is a standalone root and not a field selection
// of a preceding expression (e.g. `foo.object` or `foo . object` or `foo .? object`),
// while preserving sanctioned access via `request.object` and `request.?object`.
func isValidBoundary(data []byte, i int) bool {
	if i == 0 {
		return true
	}
	// Direct prefix cannot be an identifier byte (e.g. `xobject`)
	if isIdentifierByte(data[i-1]) {
		return false
	}

	// Skip any whitespace backwards to inspect the preceding operator token
	k := i - 1
	for k >= 0 && isWhitespaceByte(data[k]) {
		k--
	}
	if k < 0 {
		return true
	}

	// Check if preceded by optional traversal operator: "?" or ".?"
	if data[k] == '?' {
		m := k - 1
		for m >= 0 && isWhitespaceByte(data[m]) {
			m--
		}
		if m >= 0 && data[m] == '.' {
			return isRequestPrefix(data, m)
		}
		// Standalone '?' is a ternary operator (e.g. `cond ? object.spec : other`),
		// where `object` is a valid root operand.
		return true
	}

	// Check if preceded by dot operator: "."
	if data[k] == '.' {
		return isRequestPrefix(data, k)
	}

	return true
}

// isRequestPrefix reports whether the token immediately preceding the dot at dotIdx
// is `request` at a valid boundary (e.g. `request.` or `foo && request .`).
func isRequestPrefix(data []byte, dotIdx int) bool {
	m := dotIdx - 1
	for m >= 0 && isWhitespaceByte(data[m]) {
		m--
	}
	if m < 6 || !bytes.Equal(data[m-6:m+1], []byte("request")) {
		return false
	}
	beforeRequest := m - 7
	if beforeRequest < 0 {
		return true
	}
	return !isIdentifierByte(data[beforeRequest]) && data[beforeRequest] != '.'
}

// isWhitespaceByte reports whether b is an ASCII whitespace character permitted in CEL syntax.
func isWhitespaceByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

// isIdentifierByte reports whether b can be part of a CEL identifier segment.
func isIdentifierByte(b byte) bool {
	return b == '_' ||
		(b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9')
}

// VariableSelectors returns the policy variable names that data reads through
// the variables object, in order of appearance. CEL comments and string
// literals are skipped, so a name that only appears in one of them is not
// reported.
func VariableSelectors(data []byte) []string {
	var names []string
	root := []byte("variables")
	transformCEL(data, func(data []byte, i int) (int, []byte, bool) {
		if !bytes.HasPrefix(data[i:], root) || !isValidBoundary(data, i) {
			return 0, nil, false
		}
		selectors := data[i+len(root):]
		dot := skipCELTrivia(selectors, 0)
		if dot >= len(selectors) || selectors[dot] != '.' {
			return 0, nil, false
		}
		name := skipCELTrivia(selectors, dot+1)
		if name < len(selectors) && selectors[name] == '?' {
			name = skipCELTrivia(selectors, name+1)
		}
		end := name
		for end < len(selectors) && isIdentifierByte(selectors[end]) {
			end++
		}
		if end == name {
			return 0, nil, false
		}
		names = append(names, string(selectors[name:end]))
		return len(root) + end, data[i : i+len(root)+end], true
	})
	return names
}

// RewriteVariableSelectors renames references to policy variables in a CEL
// expression: an occurrence of variables.<name> becomes variables.<newName>,
// and an optional access variables.?<name> becomes variables.?<newName>,
// keeping the trivia around the selector. CEL comments and string literals are
// never rewritten.
func RewriteVariableSelectors(data []byte, renames map[string]string) []byte {
	if len(renames) == 0 {
		return data
	}
	names := make([]string, 0, len(renames))
	for name := range renames {
		names = append(names, name)
	}
	slices.Sort(names)
	root := []byte("variables")
	return transformCEL(data, func(data []byte, i int) (int, []byte, bool) {
		if !bytes.HasPrefix(data[i:], root) || !isValidBoundary(data, i) {
			return 0, nil, false
		}
		rest := data[i+len(root):]
		for _, name := range names {
			selector, matched := scanDotSelector(rest, name)
			if !matched {
				continue
			}
			var repl bytes.Buffer
			repl.Write(root)
			repl.Write(selector.trivia)
			if selector.optional {
				repl.WriteString(".?")
			} else {
				repl.WriteString(".")
			}
			repl.WriteString(renames[name])
			return len(root) + selector.length, repl.Bytes(), true
		}
		return 0, nil, false
	})
}
