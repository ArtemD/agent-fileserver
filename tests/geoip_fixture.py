#!/usr/bin/env python3
"""Write a tiny synthetic country database (MMDB) for tests; no DB-IP data.

python3 tests/geoip_fixture.py write FILE [YYYY-MM-DD]   default: today (UTC)
python3 tests/geoip_fixture.py check                     testdata/country.mmdb is current
"""

from datetime import date, datetime, timezone
import ipaddress
from pathlib import Path
import struct
import sys

COMMITTED = Path(__file__).resolve().parent.parent / "testdata/country.mmdb"
COMMITTED_DATE = date(2026, 3, 1)
# Documentation networks (RFC 5737, RFC 3849). ZZ is DB-IP's "unknown".
# IPv4 is stored under ::/96, as in DB-IP's file.
NETWORKS = {"::203.0.113.0/120": "FI", "::198.51.100.0/120": "ZZ", "2001:db8::/32": "EE"}


def control(kind, size):
    assert size < 285
    first, extra = (size, b"") if size < 29 else (29, bytes([size - 29]))
    if kind > 7:  # an extended type: its number follows the control byte
        return bytes([first, kind - 7]) + extra
    return bytes([kind << 5 | first]) + extra


def encode(value):
    if isinstance(value, str):
        raw = value.encode()
        return control(2, len(raw)) + raw
    if isinstance(value, dict):
        return control(7, len(value)) + b"".join(encode(k) + encode(v) for k, v in value.items())
    if isinstance(value, list):
        return control(11, len(value)) + b"".join(map(encode, value))
    kind, number = value  # an unsigned integer with its type: 5=16, 6=32, 9=64 bits
    raw = number.to_bytes((number.bit_length() + 7) // 8, "big")
    return control(kind, len(raw)) + raw


def build(day):
    data, offsets = b"", {}
    for code in NETWORKS.values():
        offsets[code] = len(data)
        data += encode({"country": {"iso_code": code}})
    nodes = [[None, None]]
    for text, code in NETWORKS.items():
        network = ipaddress.ip_network(text)
        bits = f"{int(network.network_address):0128b}"[:network.prefixlen]
        at = 0
        for bit in map(int, bits[:-1]):
            if nodes[at][bit] is None:
                nodes.append([None, None])
                nodes[at][bit] = len(nodes) - 1
            at = nodes[at][bit]
        nodes[at][int(bits[-1])] = code
    count = len(nodes)

    def record(value):
        number = count if value is None else count + 16 + offsets[value] if isinstance(value, str) else value
        return struct.pack(">I", number)[1:]

    epoch = int(datetime(day.year, day.month, day.day, tzinfo=timezone.utc).timestamp())
    metadata = {"binary_format_major_version": (5, 2), "binary_format_minor_version": (5, 0),
                "build_epoch": (9, epoch), "database_type": "DBIP-Country-Lite",
                "description": {"en": "Synthetic test data"}, "ip_version": (5, 6),
                "languages": ["en"], "node_count": (6, count), "record_size": (5, 24)}
    return (b"".join(record(left) + record(right) for left, right in nodes) + bytes(16) + data
            + b"\xab\xcd\xefMaxMind.com" + encode(metadata))


if __name__ == "__main__":
    if sys.argv[1:] == ["check"]:
        if not COMMITTED.is_file() or COMMITTED.read_bytes() != build(COMMITTED_DATE):
            raise SystemExit(f"testdata/country.mmdb is stale: write it with date {COMMITTED_DATE}")
    elif sys.argv[1:2] == ["write"] and len(sys.argv) in (3, 4):
        day = date.fromisoformat(sys.argv[3]) if len(sys.argv) == 4 else datetime.now(timezone.utc).date()
        Path(sys.argv[2]).write_bytes(build(day))
    else:
        raise SystemExit(__doc__)
