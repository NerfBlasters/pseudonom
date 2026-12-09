"""Optional independent-reader check. Run with Python, PyArrow and the built CLI."""

import datetime
import decimal
import os
from pathlib import Path
import subprocess
import sys
import tempfile

import pyarrow as pa
import pyarrow.parquet as pq


def main(binary):
    email = "fixture@example.test"
    columns = {
        "email": pa.array([email, None, email]),
        "customer_counter": pa.array([2**64 - 1, 0, None], pa.uint64()),
        "time": pa.array([1, 42_000_001, None], pa.time64("us")),
        "date": pa.array([datetime.date(2000, 2, 29), None, None]),
        "amount": pa.array([decimal.Decimal("123.450"), None, None]),
        "timestamp": pa.array([1, None, 1_000_000_001], pa.timestamp("ns", tz="UTC")),
        "fixed": pa.array([b"1234", b"5678", None], pa.binary(4)),
    }
    table = pa.table(columns)
    with tempfile.TemporaryDirectory() as directory:
        root = Path(directory)
        source, output = root / "source.parquet", root / "result.parquet"
        pq.write_table(table, source, store_schema=False, compression="zstd", row_group_size=1)
        config = root / "config.yaml"
        config.write_text(
            "version: 1\nsource: {type: parquet, path: source.parquet}\n"
            "output: {type: parquet, path: result.parquet}\n"
            "options: {on_unknown_column: keep}\ntables:\n- name: source\n"
            "  columns:\n  - {name: email, pattern: email}\n",
            encoding="utf-8",
        )
        subprocess.run([binary, "run", "-q", "-c", config], cwd=root,
                       env={**os.environ, "PSEUDONOM_KEY": "independent-reader-fixture"},
                       check=True)
        result = pq.ParquetFile(output, arrow_extensions_enabled=False).read()
        assert result.schema.equals(table.schema, check_metadata=False)
        for name in columns.keys() - {"email"}:
            assert table[name].equals(result[name]), name
        values = result["email"].to_pylist()
        assert values[0] == values[2] and values[0] != email and values[1] is None

        # A named timezone lives in Arrow metadata, which the writer strips.
        named_zone = table.set_column(
            table.schema.get_field_index("timestamp"), "timestamp",
            pa.array([1, None, 1_000_000_001], pa.timestamp("ns", tz="America/New_York")),
        )
        pq.write_table(named_zone, source, store_schema=True)
        output.unlink()
        refused = subprocess.run([binary, "run", "-q", "-c", config], cwd=root,
                                 capture_output=True)
        assert refused.returncode != 0 and b"timezone metadata" in refused.stderr
        assert not output.exists()


if __name__ == "__main__":
    main(Path(sys.argv[1]).resolve())
