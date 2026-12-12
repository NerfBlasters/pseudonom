"""Independent cross-format CLI checks using local synthetic inputs and PyArrow."""

import csv
from decimal import Decimal
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
import tempfile

import pyarrow as pa
import pyarrow.parquet as pq


CANARY = "fixture@example.test"


def convert(binary, root, source, output, columns, *, expect_refusal=False):
    config = {
        "version": 1,
        "source": {"type": source.suffix[1:], "path": str(source)},
        "output": {"type": output.suffix[1:], "path": str(output)},
        "options": {"on_unknown_column": "keep"},
        "tables": [{"name": source.stem, "columns": columns}],
    }
    path = root / "config.yaml"
    path.write_text(json.dumps(config), encoding="utf-8")
    proc = subprocess.run(
        [binary, "run", "-q", "-c", path],
        cwd=root,
        env={**os.environ, "PSEUDONOM_KEY": "independent-test-fixture"},
        capture_output=expect_refusal,
        check=not expect_refusal,
    )
    if expect_refusal:
        assert proc.returncode != 0 and not output.exists()


def check_writer(binary, root):
    source = root / "tab.csv"
    with source.open("w", newline="", encoding="utf-8") as stream:
        writer = csv.writer(stream)
        writer.writerow(["label", "amount", "email"])
        writer.writerow(["00042", "-12345678901234567890.0100", CANARY])
    output = root / "typed.parquet"
    convert(binary, root, source, output, [
        {"name": "amount", "pattern": "keep", "parquet_type": "decimal(24,4)"},
        {"name": "email", "pattern": "email"},
    ])
    result = pq.ParquetFile(output, arrow_extensions_enabled=False).read()
    assert result.column_names == ["label", "amount", "email"]
    assert result.schema.field("amount").type == pa.decimal128(24, 4)
    assert result["label"].to_pylist() == ["00042"]
    assert result["amount"].to_pylist() == [Decimal("-12345678901234567890.0100")]
    assert result["email"][0].as_py() != CANARY


def check_sqlite_writer(binary, root):
    source = root / "money.sqlite"
    with sqlite3.connect(source) as db:
        db.execute("CREATE TABLE money (v DECIMAL(10,2), stamp DATETIME2, local DATETIME)")
        db.execute("INSERT INTO money VALUES (?, ?, ?)",
                   (1.5, "9999-12-31 23:59:59", "2024-01-02T03:04:05+02:00"))
    output = root / "money.parquet"
    convert(binary, root, source, output, [{"name": "v", "pattern": "keep"}])
    row = pq.ParquetFile(output, arrow_extensions_enabled=False).read().to_pylist()[0]
    assert row["v"] == Decimal("1.50")
    assert row["stamp"].isoformat() == "9999-12-31T23:59:59"
    assert row["local"].isoformat() == "2024-01-02T01:04:05"


def check_reader(binary, root):
    # Three row groups distinguish a populated collection, an empty collection
    # and a null collection. The INT96 timestamp carries sub-microsecond data.
    items = [["x", None, "y"], [], None]
    pairs = [[("x", "one"), ("y", None)], [], None]
    structs = [{"x": "one", "y": None}, None, {"x": None, "y": None}]
    table = pa.table({
        "id": [1, 2, 3],
        "payload": pa.array([b"\x01\xff", None, b""], pa.binary()),
        "email": [CANARY, CANARY, None],
        "items": pa.array(items, pa.list_(pa.string())),
        "contacts": pa.array(
            [[{"email": CANARY}, None], [], [{"email": CANARY}]],
            pa.list_(pa.struct([("email", pa.string())])),
        ),
        "pairs": pa.array(pairs, pa.map_(pa.string(), pa.string())),
        "obj": pa.array(structs, pa.struct([("x", pa.string()), ("y", pa.string())])),
        "instant": pa.array([1_000_123_456_789, None, None], pa.timestamp("ns")),
    })
    source = root / "nested.parquet"
    pq.write_table(table, source, row_group_size=1, store_schema=False,
                   use_deprecated_int96_timestamps=True)
    assert any(col.physical_type == "INT96" for col in pq.ParquetFile(source).schema)
    convert(binary, root, source, root / "rewrite.parquet", [], expect_refusal=True)
    for kind in ("json", "jsonl", "csv", "sqlite"):
        output = root / ("converted." + kind)
        convert(binary, root, source, output, [
            {"name": "email", "pattern": "email"},
            {"name": "contacts[].email", "pattern": "email"},
        ])
        if kind == "json":
            records = json.loads(output.read_text(encoding="utf-8"))
        elif kind == "jsonl":
            records = [json.loads(line) for line in output.read_text(encoding="utf-8").splitlines()]
        elif kind == "csv":
            with output.open(newline="", encoding="utf-8") as stream:
                records = list(csv.DictReader(stream))
        else:
            with sqlite3.connect(output) as db:
                db.row_factory = sqlite3.Row
                records = db.execute("select * from nested order by id").fetchall()
        if kind == "sqlite":
            assert records[0]["payload"] == b"\x01\xff"
        assert len(records) == 3
        assert [int(row["id"]) for row in records] == [1, 2, 3]
        assert records[0]["email"] == records[1]["email"] != CANARY
        assert "00:16:40.123456789" in records[0]["instant"]
        aliases = []
        for index, record in enumerate(records):
            def nested(name):
                value = record[name]
                if value is None or value == "":
                    return None
                if kind in ("json", "jsonl"):
                    return value
                return json.loads(value)

            assert nested("items") == items[index]
            contacts = nested("contacts")
            if index == 1:
                assert contacts == []
            else:
                alias = contacts[0]["email"]
                assert alias and alias != CANARY
                aliases.append(alias)
                if index == 0:
                    assert contacts[1] is None
            mapping = nested("pairs")
            expected = pairs[index]
            if expected is None:
                assert mapping is None
            else:
                assert mapping == [{"key": k, "value": v} for k, v in expected]
            if kind in ("json", "jsonl"):
                assert nested("obj") == structs[index]
            else:
                # Flat targets expose typed dotted columns. A null struct and
                # a present struct of entirely null members have the same cells.
                for member in ("x", "y"):
                    expected_value = (structs[index] or {}).get(member)
                    if kind == "csv" and expected_value is None:
                        expected_value = ""
                    assert record["obj." + member] == expected_value
        assert aliases[0] == aliases[1]


if __name__ == "__main__":
    binary = Path(sys.argv[1]).resolve()
    with tempfile.TemporaryDirectory() as directory:
        root = Path(directory)
        check_writer(binary, root)
        check_sqlite_writer(binary, root)
        check_reader(binary, root)
    print("Cross-format writer and reader checks passed")
