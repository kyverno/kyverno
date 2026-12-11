# ML-DSA-65 Self-Signed Certificate Test

This test installs Kyverno with ML-DSA-65 certificates and exercises the admission webhook against a Kubernetes API server that supports ML-DSA and TLS 1.3 (Kubernetes v1.38+ built with Go 1.27+).

It checks that a policy-invalid request receives a policy denial and that a valid request is admitted. A TLS negotiation or webhook call failure fails the test.
