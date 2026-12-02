"""Exponential backoff between attempts."""
from .config import load

MAX_BACKOFF = 300  # seconds


def backoff(attempt: int, base: int | None = None) -> int:
    """Delay before retry number `attempt` (0-based): base * 2**attempt, capped."""
    if base is None:
        base = load()["retry"]["base_delay"]
    return min(base * 2 ** attempt, MAX_BACKOFF)
