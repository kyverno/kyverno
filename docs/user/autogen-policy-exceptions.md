<!-- coderabbit-ai-generated:v1 -->

# Policy exceptions for extracted pod templates

These reporting rules apply to `ValidatingPolicy` and `ImageValidatingPolicy`
when Kyverno extracts pod templates from a custom workload configured in
`autogen.podControllers.controllers`.

- If one template is exempted and another passes, Kyverno reports the exception
  as it would for a workload with only the exempted template. The result is
  normally `skip`, and the policy report includes the `exceptions` property.
  For `ValidatingPolicy`, the selected exception can set `reportResult: pass`.
- A failure in another template still takes precedence. For
  `ImageValidatingPolicy`, `validationConfigurations.required` still applies
  to matched images in templates that passed and can produce a failure if
  verification is missing.

<!-- TODO(kyverno/kyverno#18262): Document this behavior in kyverno/website's
pod controller autogen and PolicyException guides. Use a JobSet with one exempted
and one passing template to show the report result and PolicyException event. -->

Source: [kyverno/kyverno#18262](https://github.com/kyverno/kyverno/pull/18262).
