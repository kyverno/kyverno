import unittest

from check_cert_spki import MLDSA65_OID, spki_algorithm_oid


def _der(tag: int, value: bytes) -> bytes:
    length = len(value)
    if length < 128:
        encoded_length = bytes([length])
    else:
        raw = length.to_bytes((length.bit_length() + 7) // 8, "big")
        encoded_length = bytes([0x80 | len(raw)]) + raw
    return bytes([tag]) + encoded_length + value


def _oid(value: str) -> bytes:
    arcs = [int(arc) for arc in value.split(".")]
    contents = bytearray([40 * arcs[0] + arcs[1]])
    for arc in arcs[2:]:
        encoded = [arc & 0x7F]
        arc >>= 7
        while arc:
            encoded.insert(0, 0x80 | (arc & 0x7F))
            arc >>= 7
        contents.extend(encoded)
    return _der(0x06, bytes(contents))


def _certificate(public_key_oid: str, signature_oid: str) -> bytes:
    def algorithm(oid: str) -> bytes:
        return _der(0x30, _oid(oid))

    spki = _der(0x30, algorithm(public_key_oid) + _der(0x03, b"\x00\x01"))
    tbs = _der(
        0x30,
        _der(0x02, b"\x01")
        + algorithm(signature_oid)
        + _der(0x30, b"")  # issuer
        + _der(0x30, b"")  # validity
        + _der(0x30, b"")  # subject
        + spki,
    )
    return _der(0x30, tbs + algorithm(signature_oid) + _der(0x03, b"\x00\x01"))


class SubjectPublicKeyInfoTest(unittest.TestCase):
    def test_reads_mldsa65_public_key_oid(self):
        self.assertEqual(
            spki_algorithm_oid(_certificate(MLDSA65_OID, MLDSA65_OID)), MLDSA65_OID
        )

    def test_ignores_mldsa65_signature_oid_when_public_key_is_rsa(self):
        rsa_oid = "1.2.840.113549.1.1.1"
        self.assertEqual(
            spki_algorithm_oid(_certificate(rsa_oid, MLDSA65_OID)), rsa_oid
        )


if __name__ == "__main__":
    unittest.main()
