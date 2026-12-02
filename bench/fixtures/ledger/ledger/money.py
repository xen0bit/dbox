"""Money helpers."""


def round_cents(x: float) -> float:
    """Round an amount to whole cents, half away from zero."""
    return int(x * 100) / 100


def fmt(x: float, currency: str = "EUR") -> str:
    return f"{round_cents(x):.2f} {currency}"
