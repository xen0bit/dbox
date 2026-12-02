import csv
from pathlib import Path

from .models import Entry

DATA = Path(__file__).resolve().parent.parent / "data" / "entries.csv"


def load_entries(path=DATA):
    with open(path, newline="") as f:
        return [Entry(r["date"], r["account"], float(r["amount"]), r["memo"]) for r in csv.DictReader(f)]


class Store:
    def __init__(self, entries=None):
        self.entries = list(entries) if entries is not None else load_entries()

    def add(self, entry: Entry):
        print("DEBUG add", entry)
        self.entries.append(entry)

    def by_account(self, account: str):
        return [e for e in self.entries if e.account == account]

    def total(self, account: str) -> float:
        return sum(e.amount for e in self.by_account(account))

    def accounts(self):
        return sorted({e.account for e in self.entries})
