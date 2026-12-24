#!/usr/bin/env python3
"""Fail when benchstat finds a significant latency regression above 10%."""

import csv
import re
import sys


REQUIRED_BENCHMARKS = {
    "DecodeGrantCreated",
    "EncodeGrantCursor",
    "EncodeInstitutionCursor",
    "GrantsPageFilteredBySponsor",
}
THRESHOLD_PERCENT = 10.0
SIGNIFICANCE_LEVEL = 0.05


def main(path):
    found = set()
    regressions = []
    in_latency_table = False

    with open(path, newline="", encoding="utf-8") as report:
        for row in csv.reader(report):
            if len(row) >= 2 and row[1] in {"sec/op", "B/op", "allocs/op"}:
                in_latency_table = row[1] == "sec/op"
                continue
            if not in_latency_table or len(row) < 7 or not row[0]:
                continue
            if row[0] == "geomean":
                continue

            name = row[0]
            found.update(benchmark for benchmark in REQUIRED_BENCHMARKS if benchmark in name)
            p_value = re.search(r"\bp=(\d+(?:\.\d+)?)\b", row[6])
            delta = re.fullmatch(r"\s*([+-]?\d+(?:\.\d+)?)%\s*", row[5])
            if p_value is None or (delta is None and row[5].strip() != "~"):
                raise ValueError(f"could not parse benchstat result for {name}: {row}")
            if delta is None:
                continue

            change = float(delta.group(1))
            probability = float(p_value.group(1))
            if change > THRESHOLD_PERCENT and probability < SIGNIFICANCE_LEVEL:
                regressions.append((name, change, probability))

    missing = REQUIRED_BENCHMARKS - found
    if missing:
        raise ValueError(f"benchstat report is missing benchmarks: {', '.join(sorted(missing))}")
    if regressions:
        for name, change, probability in regressions:
            print(f"Regression: {name} is {change:.2f}% slower (p={probability:.3f})")
        return 1

    print(f"No statistically significant latency regressions above {THRESHOLD_PERCENT:.0f}%.")
    return 0


if __name__ == "__main__":
    if len(sys.argv) != 2:
        print(f"Usage: {sys.argv[0]} benchstat.csv", file=sys.stderr)
        sys.exit(2)
    try:
        sys.exit(main(sys.argv[1]))
    except (OSError, ValueError) as error:
        print(error, file=sys.stderr)
        sys.exit(2)
