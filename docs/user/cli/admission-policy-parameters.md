<!-- coderabbit-ai-generated:v1 -->

# Parameter namespaces in offline admission policy evaluation

When `kyverno apply` or `kyverno test` evaluates a native ValidatingAdmissionPolicy or MutatingAdmissionPolicy offline, an explicit `spec.paramRef.namespace` on the binding limits parameter selection to that namespace. An object in another namespace cannot match, even if it has the requested name or satisfies the label selector.

<!-- TODO(#18649): Update the kyverno/website CLI apply and test guides to explain explicit parameter namespaces and remind users to review CI expectations for fixtures that supply parameters from multiple namespaces. -->
