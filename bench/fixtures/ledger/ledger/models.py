from dataclasses import dataclass

CURRENCY = "EUR"


@dataclass
class Entry:
    date: str      # YYYY-MM-DD
    account: str
    amount: float  # negative = money out
    memo: str = ""

    @property
    def month(self) -> str:
        return self.date[:7]
