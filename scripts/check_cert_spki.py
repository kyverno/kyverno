#!/usr/bin/env python3
"""Read an X.509 certificate from stdin and check its SPKI algorithm OID."""

import sys

MLDSA65_OID = "2.16.840.1.101.3.4.3.18"


def _tlv(data: bytes, offset: int) -> tuple[int, bytes, int]:
    if offset >= len(data):
        raise ValueError("truncated DER tag")
    tag = data[offset]
    offset += 1
    if offset >= len(data):
        raise ValueError("truncated DER length")
    length = data[offset]
    offset += 1
    if length & 0x80:
        count = length & 0x7F
        if count == 0 or count > 4 or offset + count > len(data):
            raise ValueError("invalid DER length")
        length = int.from_bytes(data[offset : offset + count], "big")
        offset += count
    end = offset + length
    if end > len(data):
        raise ValueError("truncated DER value")
    return tag, data[offset:end], end


def _children(sequence: bytes) -> list[tuple[int, bytes]]:
    result = []
    offset = 0
    while offset < len(sequence):
        tag, value, offset = _tlv(sequence, offset)
        result.append((tag, value))
    return result


def _oid(value: bytes) -> str:
    if not value:
        raise ValueError("empty object identifier")
    first = value[0]
    first_arc = min(first // 40, 2)
    arcs = [first_arc, first - first_arc * 40]
    current = 0
    for byte in value[1:]:
        current = (current << 7) | (byte & 0x7F)
        if byte & 0x80 == 0:
            arcs.append(current)
            current = 0
    if value[-1] & 0x80:
        raise ValueError("truncated object identifier")
    return ".".join(str(arc) for arc in arcs)


def spki_algorithm_oid(certificate: bytes) -> str:
    cert_tag, cert_value, cert_end = _tlv(certificate, 0)
    if cert_tag != 0x30 or cert_end != len(certificate):
        raise ValueError("invalid certificate sequence")
    cert_fields = _children(cert_value)
    if len(cert_fields) != 3 or cert_fields[0][0] != 0x30:
        raise ValueError("invalid certificate fields")

    tbs_fields = _children(cert_fields[0][1])
    index = 1 if tbs_fields and tbs_fields[0][0] == 0xA0 else 0
    # version (optional), serial number, signature, issuer, validity, subject,
    # then SubjectPublicKeyInfo.
    spki_index = index + 5
    if len(tbs_fields) <= spki_index or tbs_fields[spki_index][0] != 0x30:
        raise ValueError("certificate has no SubjectPublicKeyInfo")
    spki_fields = _children(tbs_fields[spki_index][1])
    if not spki_fields or spki_fields[0][0] != 0x30:
        raise ValueError("invalid SubjectPublicKeyInfo algorithm")
    algorithm_fields = _children(spki_fields[0][1])
    if not algorithm_fields or algorithm_fields[0][0] != 0x06:
        raise ValueError("SubjectPublicKeyInfo has no algorithm OID")
    return _oid(algorithm_fields[0][1])


def main() -> int:
    expected = sys.argv[1] if len(sys.argv) > 1 else MLDSA65_OID
    try:
        actual = spki_algorithm_oid(sys.stdin.buffer.read())
    except ValueError as error:
        print(f"invalid X.509 certificate: {error}", file=sys.stderr)
        return 2
    if actual != expected:
        print(f"expected public-key OID {expected}, got {actual}", file=sys.stderr)
        return 1
    print(f"public-key OID is {actual}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
