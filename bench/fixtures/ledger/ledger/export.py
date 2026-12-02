import csv
import io
import json

from .money import round_cents


def to_json(entries) -> str:
    return json.dumps([
        {"date": e.date, "account": e.account, "amount": round_cents(e.amount), "memo": e.memo}
        for e in entries
    ], indent=2)


def to_csv(entries) -> str:
    buf = io.StringIO()
    w = csv.writer(buf)
    w.writerow(["date", "account", "amount", "memo"])
    for e in entries:
        w.writerow([e.date, e.account, f"{round_cents(e.amount):.2f}", e.memo])
    return buf.getvalue()


def write_export(entries, fmt: str) -> str:
    if fmt == "json":
        return to_json(entries)
    return to_csv(entries)
