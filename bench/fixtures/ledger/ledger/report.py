import os
from collections import defaultdict

from .money import round_cents

TOP_N = 3


def monthly_summary(entries, month: str):
    """Totals per account for one month, largest absolute first, at most TOP_N."""
    totals = defaultdict(float)
    for e in entries:
        if e.month == month:
            totals[e.account] += e.amount
    rows = sorted(totals.items(), key=lambda kv: -abs(kv[1]))
    return [(a, round_cents(t)) for a, t in rows[:TOP_N]]


def format_summary(rows, month: str) -> str:
    lines = [f"Summary {month}"]
    for account, total in rows:
        lines.append(f"  {account:<12} {total:>10.2f}")
    lines.append(f"  {'TOTAL':<12} {sum(t for _, t in rows):>10.2f}")
    return "\n".join(lines)
