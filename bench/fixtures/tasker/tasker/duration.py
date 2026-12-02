"""Durations like "90s", "5m", "2h" as seconds."""

UNITS = {"s": 1, "m": 60, "h": 3600, "d": 86400}


def parse_duration(text: str) -> int:
    """Parse a duration such as "45s", "10m" or "2h" into seconds."""
    text = text.strip().lower()
    if not text:
        raise ValueError("empty duration")
    unit = text[-1]
    if unit not in UNITS:
        raise ValueError(f"unknown unit in {text!r}")
    return int(text[:-1]) * UNITS[unit]


def format_duration(seconds: int) -> str:
    for unit in ("d", "h", "m"):
        if seconds % UNITS[unit] == 0 and seconds >= UNITS[unit]:
            return f"{seconds // UNITS[unit]}{unit}"
    return f"{seconds}s"
