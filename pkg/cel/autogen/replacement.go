package autogen

import (
	"bytes"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/operators"
	"github.com/google/cel-go/ext"
	"k8s.io/apimachinery/pkg/util/sets"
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

// ApplyMutatingJSONPatchCEL converts a pod-shaped JSONPatch expression for
// config's pod template. Its object and oldObject selectors move the same way
// ApplyMutatingCEL moves them, and every patch it returns has its path and from
// pointers moved under the template at evaluation time, so computed pointers
// and escaped string literals are mapped by their value. /spec and /metadata
// move, the way an ApplyConfiguration places its whole value under the
// template, and so does the root pointer "", which addresses the pod as a whole.
// /metadata/name and /metadata/namespace identify the workload as they do for
// the selector rewrite, so they stay. A pointer already under
// /spec/template or /spec/jobTemplate is left as written, like an already
// rewritten selector. Object constructor type names are left as written too: a
// JSONPatch value is not nested under the template, so its type paths do not
// change.
func ApplyMutatingJSONPatchCEL(data []byte, config string) []byte {
	if len(bytes.TrimSpace(data)) == 0 {
		return data
	}
	_, metaRepl := mutatingTemplatePaths(config)
	rewritten := ApplyMutatingSelectorCEL(data, config)
	prefix := strconv.Quote("/" + strings.ReplaceAll(strings.TrimSuffix(metaRepl, ".metadata"), ".", "/"))
	movePointer := func(pointer string) string {
		under := func(root string) string {
			return "(" + pointer + " == " + strconv.Quote(root) + " || " + pointer + ".startsWith(" + strconv.Quote(root+"/") + "))"
		}
		moved := pointer + " == \"\" || " + under("/spec") + " && !" + under("/spec/template") + " && !" + under("/spec/jobTemplate") +
			" || " + under("/metadata") + " && !" + under("/metadata/name") + " && !" + under("/metadata/namespace")
		return "(" + moved + " ? " + prefix + " + " + pointer + " : " + pointer + ")"
	}
	var out bytes.Buffer
	out.WriteString("(\n")
	out.Write(rewritten)
	out.WriteString("\n).map(patch, JSONPatch{op: patch.op, path: ")
	out.WriteString(movePointer("patch.path"))
	out.WriteString(", ?from: has(patch.from) ? optional.of(")
	out.WriteString(movePointer("patch.from"))
	out.WriteString(") : optional.none(), ?value: patch.?value})")
	return out.Bytes()
}

func ApplyMutatingSelectorCEL(data []byte, config string) []byte {
	specRepl, metaRepl := mutatingTemplatePaths(config)
	roots := [][]byte{[]byte("object"), []byte("oldObject")}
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
	return transformRoots(data, [][]byte{root}, func(data []byte, i int, root []byte) (int, []byte, bool) {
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
	return transformRoots(data, roots, func(data []byte, i int, root []byte) (int, []byte, bool) {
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
	return transformRoots(data, roots, func(data []byte, i int, root []byte) (int, []byte, bool) {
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

// transformRoots runs transformCEL and calls rewrite wherever one of roots starts
// at a valid root boundary.
func transformRoots(data []byte, roots [][]byte, rewrite func(data []byte, i int, root []byte) (int, []byte, bool)) []byte {
	// rootDots has an entry for each dot in the code, true when it qualifies a name
	// from the root, as in `.object`, rather than selects a field of a preceding
	// operand. Each dot is classified when the single pass reaches it, so a root
	// never rescans what precedes it.
	rootDots := map[int]bool{}
	// last is the latest code byte that is not whitespace. transformCEL skips
	// comments and string contents, so a string is seen as its opening quote.
	// prev is the code byte before last. Both skip comments, so a boundary check
	// sees the real neighbouring tokens even across a comment.
	last, prev := -1, -1
	return transformCEL(data, func(data []byte, i int) (int, []byte, bool) {
		if root, ok := matchRoot(data, i, roots, last, prev, rootDots); ok {
			if advance, repl, ok := rewrite(data, i, root); ok {
				prev, last = -1, i+advance-1
				return advance, repl, true
			}
		}
		if data[i] == '.' {
			rootDots[i] = !endsOperand(data, last)
		}
		if !isWhitespaceByte(data[i]) {
			prev, last = last, i
		}
		return 0, nil, false
	})
}

// matchRoot checks whether data[i:] begins with one of roots at a valid root boundary.
func matchRoot(data []byte, i int, roots [][]byte, last, prev int, rootDots map[int]bool) ([]byte, bool) {
	for _, root := range roots {
		if bytes.HasPrefix(data[i:], root) {
			after := i + len(root)
			if (after == len(data) || !isIdentifierByte(data[after])) && isValidBoundary(data, i, last, prev, rootDots) {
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
// while preserving sanctioned access via `request.object` and `request.?object`
// and the root-qualified `.object`.
func isValidBoundary(data []byte, i, last, prev int, rootDots map[int]bool) bool {
	if i == 0 {
		return true
	}
	// Direct prefix cannot be an identifier byte (e.g. `xobject`)
	if isIdentifierByte(data[i-1]) {
		return false
	}
	// last and prev are the code bytes before i, so a comment between a selector
	// and its operand does not hide the operator
	if last < 0 {
		return true
	}

	// Check if preceded by optional traversal operator: "?" or ".?"
	if data[last] == '?' {
		if prev >= 0 && data[prev] == '.' {
			return isRequestPrefix(data, prev, rootDots)
		}
		// Standalone '?' is a ternary operator (e.g. `cond ? object.spec : other`),
		// where `object` is a valid root operand.
		return true
	}

	// Check if preceded by dot operator: "."
	if data[last] == '.' {
		return rootDots[last] || isRequestPrefix(data, last, rootDots)
	}

	return true
}

// isRequestPrefix reports whether the token immediately preceding the dot at dotIdx
// is `request` at a valid boundary (e.g. `request.` or `foo && request .`).
func isRequestPrefix(data []byte, dotIdx int, rootDots map[int]bool) bool {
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
	if data[beforeRequest] == '.' {
		return rootDots[beforeRequest]
	}
	return !isIdentifierByte(data[beforeRequest])
}

// endsOperand reports whether the code byte at last ends an operand, so that a
// dot following it selects a field. A negative last means no code precedes.
func endsOperand(data []byte, last int) bool {
	if last < 0 {
		return false
	}
	switch data[last] {
	case ')', ']', '}', '"', '\'', '`', '.':
		return true
	}
	if !isIdentifierByte(data[last]) {
		return false
	}
	// `in` is the only operator spelled like an identifier
	start := last
	for start > 0 && isIdentifierByte(data[start-1]) {
		start--
	}
	return string(data[start:last+1]) != "in" || (start > 0 && data[start-1] == '.')
}

// isWhitespaceByte reports whether b is an ASCII whitespace character permitted in CEL syntax.
func isWhitespaceByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == '\f'
}

// isIdentifierByte reports whether b can be part of a CEL identifier segment.
func isIdentifierByte(b byte) bool {
	return b == '_' ||
		(b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9')
}

var variableParserEnv = sync.OnceValues(func() (*cel.Env, error) {
	return cel.NewEnv(cel.OptionalTypes(), ext.Bindings())
})

// BindsObjectLocally reports whether data declares a comprehension iterator,
// accumulator or cel.bind variable named object or oldObject. The selector
// rewrite is textual, so it cannot tell such a local from the admission object
// and would move the local's selectors too. An expression the parser rejects
// reports false: it does not compile for the pod either.
func BindsObjectLocally(data []byte) bool {
	env, err := variableParserEnv()
	if err != nil {
		return false
	}
	parsed, issues := env.Parse(string(data))
	if issues != nil && issues.Err() != nil {
		return false
	}
	binds := false
	ast.PostOrderVisit(parsed.NativeRep().Expr(), ast.NewExprVisitor(func(expr ast.Expr) {
		if expr.Kind() != ast.ComprehensionKind {
			return
		}
		comp := expr.AsComprehension()
		for _, name := range []string{comp.IterVar(), comp.IterVar2(), comp.AccuVar()} {
			if name == "object" || name == "oldObject" {
				binds = true
			}
		}
	}))
	return binds
}

// VariableSelectors returns the policy variable names that data reads through
// the policy-level variables namespace, in order of appearance. Local bindings
// (such as comprehension iterators or cel.bind variables named `variables`),
// CEL comments, and string literals are ignored.
func VariableSelectors(data []byte) []string {
	names, _ := AnalyzeVariableSelectors(data)
	return names
}

// AnalyzeVariableSelectors inspects data using the CEL parser and AST to
// discover policy-level `variables` references while respecting comprehension
// and binding scopes. It returns the discovered variable names in order of
// appearance, and reports opaque=true when the policy-level `variables`
// namespace is accessed indirectly in a way whose exact field names cannot be
// determined statically (for example `variables[dynamicKey]`, passing
// `variables` to a function, or an unparseable expression).
func AnalyzeVariableSelectors(data []byte) ([]string, bool) {
	env, err := variableParserEnv()
	if err != nil {
		return scanVariableSelectorsFallback(data), bytes.Contains(data, []byte("variables"))
	}
	parsed, issues := env.Parse(string(data))
	if issues != nil && issues.Err() != nil {
		return scanVariableSelectorsFallback(data), bytes.Contains(data, []byte("variables"))
	}
	native := parsed.NativeRep()
	names, _, opaque := walkVariableAccess(native.Expr(), data, nil, nil)
	return names, opaque
}

// TypedVariableSelectors is AnalyzeVariableSelectors without the field reads
// whose value, going by the variable's definition, holds no constructor and so
// does not depend on the type names the variable was built with. definitions maps
// each variable name to its expression.
func TypedVariableSelectors(data []byte, definitions map[string]string) ([]string, bool) {
	env, err := variableParserEnv()
	if err != nil {
		return AnalyzeVariableSelectors(data)
	}
	parsed, issues := env.Parse(string(data))
	if issues != nil && issues.Err() != nil {
		return AnalyzeVariableSelectors(data)
	}
	names, _, opaque := walkVariableAccess(parsed.NativeRep().Expr(), data, nil, func(name string, path []string) bool {
		definition, issues := env.Parse(definitions[name])
		return (issues == nil || issues.Err() == nil) && constructorFreeAt(definition.NativeRep().Expr(), path)
	})
	return names, opaque
}

// constructorFreeAt reports whether the value expr holds at path can be shown to
// contain no constructor. It follows constructor fields and string map keys, and
// reports false for anything else it cannot see through, such as a variable.
func constructorFreeAt(expr ast.Expr, path []string) bool {
	free := true
	ast.PreOrderVisit(expr, ast.NewExprVisitor(func(e ast.Expr) {
		if e.Kind() == ast.StructKind || variablesIdent(e) != nil {
			free = false
		}
	}))
	if free || len(path) == 0 {
		return free
	}
	switch expr.Kind() {
	case ast.StructKind:
		for _, entry := range expr.AsStruct().Fields() {
			if field := entry.AsStructField(); field.Name() == path[0] {
				return constructorFreeAt(field.Value(), path[1:])
			}
		}
	case ast.MapKind:
		for _, entry := range expr.AsMap().Entries() {
			pair := entry.AsMapEntry()
			if pair.Key().Kind() == ast.LiteralKind && pair.Key().AsLiteral().Value() == path[0] {
				return constructorFreeAt(pair.Value(), path[1:])
			}
		}
	}
	return false
}

func scanVariableSelectorsFallback(data []byte) []string {
	var names []string
	root := []byte("variables")
	transformRoots(data, [][]byte{root}, func(data []byte, i int, root []byte) (int, []byte, bool) {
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

// ReferencedVariable returns the policy variable name when the whole of data is
// a read of that variable, such as variables.name or variables['name'], with any
// parentheses and CEL trivia around it. A larger expression that merely reads a
// variable, has() and optional access report false.
func ReferencedVariable(data []byte) (string, bool) {
	env, err := variableParserEnv()
	if err != nil {
		return "", false
	}
	parsed, issues := env.Parse(string(data))
	if issues != nil && issues.Err() != nil {
		return "", false
	}
	expr := parsed.NativeRep().Expr()
	switch expr.Kind() {
	case ast.SelectKind:
		sel := expr.AsSelect()
		if !sel.IsTestOnly() && isVariablesNamespaceExpr(sel.Operand(), nil) {
			return sel.FieldName(), true
		}
	case ast.CallKind:
		call := expr.AsCall()
		if call.FunctionName() == operators.Index && len(call.Args()) == 2 &&
			isVariablesNamespaceExpr(call.Args()[0], nil) && call.Args()[1].Kind() == ast.LiteralKind {
			name, ok := call.Args()[1].AsLiteral().Value().(string)
			return name, ok
		}
	}
	return "", false
}

type variableAccessSite struct {
	name      string
	operandID int64
	litID     int64 // non-zero for bracket index selectors
}

func walkVariableAccess(root ast.Expr, data []byte, renames map[string]string, skipRead func(name string, path []string) bool) ([]string, []variableAccessSite, bool) {
	var names []string
	var sites []variableAccessSite
	opaque := false

	var visit func(expr ast.Expr, shadowed sets.Set[string])
	visit = func(expr ast.Expr, shadowed sets.Set[string]) {
		if expr == nil {
			return
		}
		switch expr.Kind() {
		case ast.IdentKind:
			if isVariablesNamespaceExpr(expr, shadowed) {
				opaque = true
			}
		case ast.SelectKind:
			sel := expr.AsSelect()
			if isVariablesNamespaceExpr(sel.Operand(), shadowed) {
				name := sel.FieldName()
				names = append(names, name)
				if _, ok := renames[name]; ok {
					sites = append(sites, variableAccessSite{name: name, operandID: variablesIdent(sel.Operand()).ID()})
				}
				return
			}
			if skipRead != nil {
				if name, path, ok := variableFieldRead(expr, shadowed); ok && skipRead(name, path) {
					return
				}
			}
			visit(sel.Operand(), shadowed)
		case ast.CallKind:
			call := expr.AsCall()
			fn := call.FunctionName()
			if (fn == operators.OptSelect || fn == operators.Index || fn == "_[?_]") &&
				len(call.Args()) == 2 && isVariablesNamespaceExpr(call.Args()[0], shadowed) {
				arg1 := call.Args()[1]
				if arg1.Kind() == ast.LiteralKind {
					if name, ok := arg1.AsLiteral().Value().(string); ok {
						names = append(names, name)
						if _, ok := renames[name]; ok {
							if fn == operators.OptSelect {
								sites = append(sites, variableAccessSite{name: name, operandID: variablesIdent(call.Args()[0]).ID()})
							} else {
								sites = append(sites, variableAccessSite{name: name, litID: arg1.ID()})
							}
						}
						return
					}
				}
				opaque = true
				visit(arg1, shadowed)
				return
			}
			if call.IsMemberFunction() {
				visit(call.Target(), shadowed)
			}
			for _, arg := range call.Args() {
				visit(arg, shadowed)
			}
		case ast.ComprehensionKind:
			comp := expr.AsComprehension()
			visit(comp.IterRange(), shadowed)
			visit(comp.AccuInit(), shadowed)

			condShadowed := shadowed.Clone()
			if comp.AccuVar() != "" {
				condShadowed.Insert(comp.AccuVar())
			}
			visit(comp.LoopCondition(), condShadowed)

			stepShadowed := condShadowed.Clone()
			if comp.IterVar() != "" {
				stepShadowed.Insert(comp.IterVar())
			}
			if comp.HasIterVar2() && comp.IterVar2() != "" {
				stepShadowed.Insert(comp.IterVar2())
			}
			visit(comp.LoopStep(), stepShadowed)
			visit(comp.Result(), condShadowed)
		case ast.ListKind:
			for _, elem := range expr.AsList().Elements() {
				visit(elem, shadowed)
			}
		case ast.MapKind:
			for _, entry := range expr.AsMap().Entries() {
				me := entry.AsMapEntry()
				visit(me.Key(), shadowed)
				visit(me.Value(), shadowed)
			}
		case ast.StructKind:
			for _, field := range expr.AsStruct().Fields() {
				visit(field.AsStructField().Value(), shadowed)
			}
		}
	}

	visit(root, sets.New[string]())
	return names, sites, opaque
}

// variableFieldRead splits a chain of field selections on a policy variable,
// such as variables.name.metadata.labels, into the variable name and the fields
// read from it.
func variableFieldRead(expr ast.Expr, shadowed sets.Set[string]) (string, []string, bool) {
	var path []string
	for expr.Kind() == ast.SelectKind {
		sel := expr.AsSelect()
		if isVariablesNamespaceExpr(sel.Operand(), shadowed) {
			slices.Reverse(path)
			return sel.FieldName(), path, true
		}
		path = append(path, sel.FieldName())
		expr = sel.Operand()
	}
	return "", nil, false
}

// isVariablesNamespaceExpr reports whether expr reads the policy-level
// variables namespace. A local binding named `variables` shadows the
// unqualified name only: the root-qualified `.variables` always resolves to the
// policy-level namespace.
func isVariablesNamespaceExpr(expr ast.Expr, shadowed sets.Set[string]) bool {
	ident := variablesIdent(expr)
	if ident == nil {
		return false
	}
	return ident.AsIdent() != "variables" || !shadowed.Has("variables")
}

// variablesIdent returns the `variables` or `.variables` identifier that expr
// denotes, looking through dyn() conversions, or nil if there is none.
func variablesIdent(expr ast.Expr) ast.Expr {
	if expr == nil {
		return nil
	}
	switch expr.Kind() {
	case ast.IdentKind:
		if strings.TrimPrefix(expr.AsIdent(), ".") == "variables" {
			return expr
		}
	case ast.CallKind:
		call := expr.AsCall()
		if !call.IsMemberFunction() && strings.TrimPrefix(call.FunctionName(), ".") == "dyn" && len(call.Args()) == 1 {
			return variablesIdent(call.Args()[0])
		}
	}
	return nil
}

// RewriteVariableSelectors renames references to policy variables in a CEL
// expression: an occurrence of variables.<name> becomes variables.<newName>,
// and an optional access variables.?<name> becomes variables.?<newName>,
// keeping the trivia around the selector. Local bindings named `variables`,
// CEL comments, and string literals are never rewritten.
func RewriteVariableSelectors(data []byte, renames map[string]string) []byte {
	if len(renames) == 0 {
		return data
	}
	env, err := variableParserEnv()
	if err != nil {
		return rewriteVariableSelectorsFallback(data, renames)
	}
	parsed, issues := env.Parse(string(data))
	if issues != nil && issues.Err() != nil {
		return rewriteVariableSelectorsFallback(data, renames)
	}
	native := parsed.NativeRep()
	info := native.SourceInfo()
	_, sites, _ := walkVariableAccess(native.Expr(), data, renames, nil)
	if len(sites) == 0 {
		return data
	}

	runeToByte := buildRuneToByteOffsets(data)
	type textEdit struct {
		start int
		end   int
		repl  []byte
	}
	var edits []textEdit

	for _, site := range sites {
		newName := renames[site.name]
		if site.litID != 0 {
			r, ok := info.GetOffsetRange(site.litID)
			if !ok || int(r.Start) < 0 || int(r.Stop) >= len(runeToByte) {
				continue
			}
			litStart := runeToByte[r.Start]
			litEnd := runeToByte[r.Stop]
			if repl, ok := rewriteCELStringLiteral(data[litStart:litEnd], newName); ok {
				edits = append(edits, textEdit{start: litStart, end: litEnd, repl: repl})
			}
			continue
		}

		r, ok := info.GetOffsetRange(site.operandID)
		if !ok || int(r.Stop) < 0 || int(r.Stop) >= len(runeToByte) {
			continue
		}
		pos := runeToByte[r.Stop]
		// If the operand was parenthesized (e.g. `(variables).meta`), advance past closing parens.
		for {
			next := skipCELTrivia(data, pos)
			if next < len(data) && data[next] == ')' {
				pos = next + 1
				continue
			}
			break
		}
		selector, matched := scanDotSelector(data[pos:], site.name)
		if !matched {
			continue
		}
		var repl bytes.Buffer
		repl.Write(selector.trivia)
		if selector.optional {
			repl.WriteString(".?")
		} else {
			repl.WriteString(".")
		}
		repl.WriteString(newName)
		edits = append(edits, textEdit{start: pos, end: pos + selector.length, repl: repl.Bytes()})
	}

	if len(edits) == 0 {
		return data
	}
	sort.Slice(edits, func(i, j int) bool {
		return edits[i].start < edits[j].start
	})
	var out bytes.Buffer
	out.Grow(len(data))
	cursor := 0
	for _, edit := range edits {
		if edit.start < cursor {
			continue
		}
		out.Write(data[cursor:edit.start])
		out.Write(edit.repl)
		cursor = edit.end
	}
	out.Write(data[cursor:])
	return out.Bytes()
}

func buildRuneToByteOffsets(data []byte) []int {
	offsets := make([]int, 0, len(data)+1)
	for i := 0; i < len(data); {
		offsets = append(offsets, i)
		_, size := utf8.DecodeRune(data[i:])
		i += size
	}
	offsets = append(offsets, len(data))
	return offsets
}

type celStringDelimiter struct {
	prefix []byte
	suffix []byte
}

var celStringDelimiters = []celStringDelimiter{
	{[]byte("r'''"), []byte("'''")},
	{[]byte("R'''"), []byte("'''")},
	{[]byte(`r"""`), []byte(`"""`)},
	{[]byte(`R"""`), []byte(`"""`)},
	{[]byte("'''"), []byte("'''")},
	{[]byte(`"""`), []byte(`"""`)},
	{[]byte("r'"), []byte("'")},
	{[]byte("R'"), []byte("'")},
	{[]byte(`r"`), []byte(`"`)},
	{[]byte(`R"`), []byte(`"`)},
	{[]byte("'"), []byte("'")},
	{[]byte(`"`), []byte(`"`)},
}

func rewriteCELStringLiteral(lit []byte, newName string) ([]byte, bool) {
	for _, delim := range celStringDelimiters {
		if len(lit) >= len(delim.prefix)+len(delim.suffix) && bytes.HasPrefix(lit, delim.prefix) && bytes.HasSuffix(lit, delim.suffix) {
			if strings.ContainsAny(newName, "'\"\\\n\r") {
				return []byte(strconv.Quote(newName)), true
			}
			var repl bytes.Buffer
			repl.Write(delim.prefix)
			repl.WriteString(newName)
			repl.Write(delim.suffix)
			return repl.Bytes(), true
		}
	}
	return nil, false
}

func rewriteVariableSelectorsFallback(data []byte, renames map[string]string) []byte {
	names := make([]string, 0, len(renames))
	for name := range renames {
		names = append(names, name)
	}
	slices.Sort(names)
	root := []byte("variables")
	return transformRoots(data, [][]byte{root}, func(data []byte, i int, root []byte) (int, []byte, bool) {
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
