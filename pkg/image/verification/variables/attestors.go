package variables

import (
	"context"
	"fmt"

	"github.com/google/cel-go/cel"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	celcompiler "github.com/kyverno/kyverno/pkg/cel/compiler"
	"github.com/kyverno/sdk/extensions/cel/utils"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

type CompiledAttestor struct {
	Key               string
	val               v1beta1.Attestor
	keyProg           cel.Program
	certProg          cel.Program
	certChainProg     cel.Program
	notaryCertProg    cel.Program
	notaryTSACertProg cel.Program
	trustedRootProg   cel.Program
	// subjectProgs holds one program per keyless identity that declares a
	// SubjectExpression, indexed like Cosign.Keyless.Identities.
	subjectProgs map[int]cel.Program
}

// UsesExpressions reports whether the attestor's key, certificates, trusted root,
// or keyless subject expressions come from a CEL expression.
func (c *CompiledAttestor) UsesExpressions() bool {
	return c.keyProg != nil || c.certProg != nil || c.certChainProg != nil || c.notaryCertProg != nil || c.notaryTSACertProg != nil || c.trustedRootProg != nil || len(c.subjectProgs) > 0
}

func CompileAttestors(path *field.Path, att []v1beta1.Attestor, env *cel.Env) ([]*CompiledAttestor, field.ErrorList) {
	var allErrs field.ErrorList
	compiledAttestors := make([]*CompiledAttestor, 0, len(att))
	for i, att := range att {
		path := path.Index(i)
		compiledAtt := &CompiledAttestor{
			Key: att.Name,
			val: att,
		}
		if att.IsCosign() {
			if att.Cosign.Key != nil && att.Cosign.Key.Expression != "" {
				ast, iss := env.Compile(att.Cosign.Key.Expression)
				if iss.Err() != nil {
					return nil, append(allErrs, field.Invalid(path, att.Cosign.Key, iss.Err().Error()))
				}
				prg, err := celcompiler.NewProgram(env, ast)
				if err != nil {
					return nil, append(allErrs, field.Invalid(path, att.Cosign.Key, err.Error()))
				}
				compiledAtt.keyProg = prg
			} else if att.Cosign.Certificate != nil {
				if att.Cosign.Certificate.Certificate != nil && att.Cosign.Certificate.Certificate.Expression != "" {
					ast, iss := env.Compile(att.Cosign.Certificate.Certificate.Expression)
					if iss.Err() != nil {
						return nil, append(allErrs, field.Invalid(path, att.Cosign.Certificate, iss.Err().Error()))
					}
					prg, err := celcompiler.NewProgram(env, ast)
					if err != nil {
						return nil, append(allErrs, field.Invalid(path, att.Cosign.Certificate, err.Error()))
					}
					compiledAtt.certProg = prg
				}
				if att.Cosign.Certificate.CertificateChain != nil && att.Cosign.Certificate.CertificateChain.Expression != "" {
					ast, iss := env.Compile(att.Cosign.Certificate.CertificateChain.Expression)
					if iss.Err() != nil {
						return nil, append(allErrs, field.Invalid(path, att.Cosign.Certificate, iss.Err().Error()))
					}
					prg, err := celcompiler.NewProgram(env, ast)
					if err != nil {
						return nil, append(allErrs, field.Invalid(path, att.Cosign.Certificate, err.Error()))
					}
					compiledAtt.certChainProg = prg
				}
			}
			if att.Cosign.TrustedRoot != nil && att.Cosign.TrustedRoot.Expression != "" {
				ast, iss := env.Compile(att.Cosign.TrustedRoot.Expression)
				if iss.Err() != nil {
					return nil, append(allErrs, field.Invalid(path, att.Cosign.TrustedRoot, iss.Err().Error()))
				}
				prg, err := celcompiler.NewProgram(env, ast)
				if err != nil {
					return nil, append(allErrs, field.Invalid(path, att.Cosign.TrustedRoot, err.Error()))
				}
				compiledAtt.trustedRootProg = prg
			}
			if att.Cosign.Keyless != nil {
				identitiesPath := path.Child("cosign", "keyless", "identities")
				for j, id := range att.Cosign.Keyless.Identities {
					if id.SubjectExpression == "" {
						continue
					}
					if id.Subject != "" {
						return nil, append(allErrs, field.Invalid(identitiesPath.Index(j), id, "subjectExpression and subject are mutually exclusive"))
					}
					// SubjectExpression resolves to SubjectRegExp, so accepting
					// both would silently drop one of them.
					if id.SubjectRegExp != "" {
						return nil, append(allErrs, field.Invalid(identitiesPath.Index(j), id, "subjectExpression and subjectRegExp are mutually exclusive"))
					}
					ast, iss := env.Compile(id.SubjectExpression)
					if iss.Err() != nil {
						return nil, append(allErrs, field.Invalid(identitiesPath.Index(j), id, iss.Err().Error()))
					}
					prg, err := celcompiler.NewProgram(env, ast)
					if err != nil {
						return nil, append(allErrs, field.Invalid(identitiesPath.Index(j), id, err.Error()))
					}
					if compiledAtt.subjectProgs == nil {
						compiledAtt.subjectProgs = map[int]cel.Program{}
					}
					compiledAtt.subjectProgs[j] = prg
				}
			}
		} else if att.IsNotary() {
			if att.Notary.Certs != nil && att.Notary.Certs.Expression != "" {
				ast, iss := env.Compile(att.Notary.Certs.Expression)
				if iss.Err() != nil {
					return nil, append(allErrs, field.Invalid(path, att.Notary, iss.Err().Error()))
				}
				prg, err := celcompiler.NewProgram(env, ast)
				if err != nil {
					return nil, append(allErrs, field.Invalid(path, att.Notary, err.Error()))
				}
				compiledAtt.notaryCertProg = prg
			}
			if att.Notary.TSACerts != nil && att.Notary.TSACerts.Expression != "" {
				ast, iss := env.Compile(att.Notary.TSACerts.Expression)
				if iss.Err() != nil {
					return nil, append(allErrs, field.Invalid(path, att.Notary, iss.Err().Error()))
				}
				prg, err := celcompiler.NewProgram(env, ast)
				if err != nil {
					return nil, append(allErrs, field.Invalid(path, att.Notary, err.Error()))
				}
				compiledAtt.notaryTSACertProg = prg
			}
		}
		compiledAttestors = append(compiledAttestors, compiledAtt)
	}
	return compiledAttestors, nil
}

func (c *CompiledAttestor) Evaluate(ctx context.Context, data any) (v1beta1.Attestor, error) {
	value := c.val.DeepCopy()
	if c.keyProg != nil {
		result, err := evalProgramString(ctx, c.Key, c.keyProg, data)
		if err != nil {
			return v1beta1.Attestor{}, fmt.Errorf("failed to convert key in compiled attestor: %s, error: %w", c.Key, err)
		}
		value.Cosign.Key.Data = result
	}

	if c.certProg != nil {
		result, err := evalProgramString(ctx, c.Key, c.certProg, data)
		if err != nil {
			return v1beta1.Attestor{}, fmt.Errorf("failed to convert cert in compiled attestor: %s, error: %w", c.Key, err)
		}
		value.Cosign.Certificate.Certificate.Value = result
	}

	if c.certChainProg != nil {
		result, err := evalProgramString(ctx, c.Key, c.certChainProg, data)
		if err != nil {
			return v1beta1.Attestor{}, fmt.Errorf("failed to convert cert chain in compiled attestor: %s, error: %w", c.Key, err)
		}
		value.Cosign.Certificate.CertificateChain.Value = result
	}

	if c.notaryCertProg != nil {
		result, err := evalProgramString(ctx, c.Key, c.notaryCertProg, data)
		if err != nil {
			return v1beta1.Attestor{}, fmt.Errorf("failed to convert notary cert in compiled attestor: %s, error: %w", c.Key, err)
		}
		value.Notary.Certs.Value = result
	}

	if c.notaryTSACertProg != nil {
		result, err := evalProgramString(ctx, c.Key, c.notaryTSACertProg, data)
		if err != nil {
			return v1beta1.Attestor{}, fmt.Errorf("failed to convert notary tsa cert in compiled attestor: %s, error: %w", c.Key, err)
		}
		value.Notary.TSACerts.Value = result
	}

	if c.trustedRootProg != nil {
		result, err := evalProgramString(ctx, c.Key, c.trustedRootProg, data)
		if err != nil {
			return v1beta1.Attestor{}, fmt.Errorf("failed to convert trustedRoot in compiled attestor: %s, error: %w", c.Key, err)
		}
		value.Cosign.TrustedRoot.Value = result
	}

	// SubjectExpression resolves to the subject regexp matched against the
	// certificate SAN URI, so the identity carries it as SubjectRegExp for the
	// verifier. It is mutually exclusive with SubjectRegExp by API contract.
	for i, prg := range c.subjectProgs {
		result, err := evalProgramString(ctx, c.Key, prg, data)
		if err != nil {
			return v1beta1.Attestor{}, fmt.Errorf("failed to convert subject expression in compiled attestor: %s, error: %w", c.Key, err)
		}
		// An empty SubjectRegExp means "no subject constraint" to cosign, which
		// would accept any subject on the issuer. Fail closed instead.
		if result == "" {
			return v1beta1.Attestor{}, fmt.Errorf("subject expression in compiled attestor: %s evaluated to an empty string", c.Key)
		}
		value.Cosign.Keyless.Identities[i].SubjectRegExp = result
		// Keep the evaluated value distinguishable from an inline attestor
		// that still needs compilation. Runtime verification rejects any
		// remaining SubjectExpression.
		value.Cosign.Keyless.Identities[i].SubjectExpression = ""
	}

	return *value, nil
}

func evalProgramString(ctx context.Context, key string, e cel.Program, data any) (string, error) {
	v, _, err := e.ContextEval(ctx, data)
	if err != nil {
		return "", fmt.Errorf("failed to evaluate compiled attestor: %s, error: %w", key, err)
	}
	result, err := utils.ConvertToNative[string](v)
	if err != nil {
		return "", fmt.Errorf("failed to convert expression in compiled attestor: %s, error: %w", key, err)
	}
	return result, nil
}
