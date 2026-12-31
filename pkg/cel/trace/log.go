package trace

// redacted stands in for a value that is left out of a logged trace.
const redacted = "(redacted)"

// LogEntry is a Decision in the form it is written to a log: the same layers Render prints, as
// one structured value instead of lines of text. It is a Decision's JSON (see APIVersion) with
// fields left out, under its own kind, DecisionLogEntry: the same names mean the same things, but
// it carries less, the same way Render prints less. The per-node breakdown is kept only where
// something did not pass, and the images and generations are left out.
type LogEntry struct {
	APIVersion  string          `json:"apiVersion"`
	Kind        string          `json:"kind"`
	Policy      PolicyRef       `json:"policy"`
	Resource    *ResourceRef    `json:"resource,omitempty"`
	Scope       ScopeTrace      `json:"scope,omitzero"`
	Match       []LogExpression `json:"match,omitempty"`
	Variables   []LogExpression `json:"variables,omitempty"`
	Validations []LogExpression `json:"validations,omitempty"`
	Mutations   []LogExpression `json:"mutations,omitempty"`
	// Verifications is kept in full, apart from redaction: the cache paths it shows only occur in
	// the admission controller, so the log is the only place to see them.
	Verifications        []VerificationTrace `json:"verifications,omitempty"`
	VerificationsOmitted int                 `json:"verificationsOmitted,omitempty"`
	Verdict              LogExpression       `json:"verdict"`
}

// LogExpression is one traced expression of a LogEntry.
type LogExpression struct {
	Name       string `json:"name,omitempty"`
	Status     string `json:"status,omitempty"`
	Expression string `json:"expression,omitempty"`
	Result     string `json:"result,omitempty"`
	Message    string `json:"message,omitempty"`
	Error      string `json:"error,omitempty"`
	NotApplied string `json:"notApplied,omitempty"`
	// Evaluated is the per-node breakdown, see LogEntry for when it is kept.
	Evaluated         []LogNode `json:"evaluated,omitempty"`
	LoopValuesOmitted bool      `json:"loopValuesOmitted,omitempty"`
}

// LogNode is one sub-expression of a breakdown and the value, or error, it resolved to.
type LogNode struct {
	Expression string `json:"expression"`
	Value      string `json:"value,omitempty"`
	Error      string `json:"error,omitempty"`
}

// LogValues returns d as the key/value pairs of one structured log line: the policy, the verdict
// and the trace itself as a LogEntry. The policy and verdict are also keys of their own, so a log
// can be filtered on them without reading the trace. A nil decision returns nil.
//
// A trace holds values read from the resource, and a log is read by more people than the resource
// is. So every value is cut to maxValueLen, and a value or error that may be Secret data is not
// logged at all, the same as Render (see redaction): the expressions and which of them did not
// hold are still there, the data is not.
func LogValues(d *Decision) []any {
	if d == nil {
		return nil
	}
	d = hideAttestorErrors(d)
	l := logFormat{newRedaction(d)}
	entry := LogEntry{
		APIVersion: APIVersion,
		Kind:       KindDecisionLogEntry,
		Policy:     policyRef(d),
		Resource:   resourceRef(d),
		Scope:      d.Scope,

		Verifications:        l.verifications(d.Verifications),
		VerificationsOmitted: d.VerificationsOmitted,
		Verdict: LogExpression{
			Status:     d.Verdict.Status,
			Expression: d.Verdict.Source,
			Result:     l.value(d.Verdict.Inputs, d.Verdict.Result),
			Message:    l.message(d.Verdict),
		},
	}
	if d.Verdict.Status != VerdictPass {
		l.breakdown(&entry.Verdict, d.Verdict.ExpressionTrace)
	}
	for _, m := range d.Match {
		entry.Match = append(entry.Match, l.named(m))
	}
	for _, v := range d.Variables {
		entry.Variables = append(entry.Variables, l.named(v))
	}
	// with a single validation the list would only repeat the verdict
	if len(d.Validations) > 1 {
		for _, v := range d.Validations {
			entry.Validations = append(entry.Validations, LogExpression{
				Status:     v.Status,
				Expression: v.Source,
				Result:     l.value(v.Inputs, v.Result),
			})
		}
	}
	for _, m := range d.Mutations {
		mutation := LogExpression{
			Name:       m.Name,
			Expression: m.Source,
			Result:     l.value(m.Inputs, m.Result),
			Error:      l.errorText(m.Inputs, m.Error),
			NotApplied: m.NotApplied,
		}
		if m.Error != "" {
			l.breakdown(&mutation, m.ExpressionTrace)
		}
		entry.Mutations = append(entry.Mutations, mutation)
	}
	return []any{
		"policy", d.PolicyName,
		"policyKind", d.PolicyKind,
		"verdict", d.Verdict.Status,
		"trace", entry,
	}
}

// logFormat holds what decides how a value is logged.
type logFormat struct {
	redaction
}

func (l logFormat) value(in Inputs, v string) string {
	return clip(l.redaction.value(in, v))
}

func (l logFormat) named(n NamedExpressionTrace) LogExpression {
	return LogExpression{Name: n.Name, Expression: n.Source, Result: l.value(n.Inputs, n.Result)}
}

func (l logFormat) breakdown(e *LogExpression, et ExpressionTrace) {
	e.LoopValuesOmitted = et.LoopValuesOmitted
	for _, n := range et.Nodes {
		e.Evaluated = append(e.Evaluated, LogNode{Expression: n.Expression, Value: l.value(n.Inputs, n.Value), Error: l.errorText(n.Inputs, n.Error)})
	}
}
