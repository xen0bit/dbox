"""Settings from config/<env>.toml; the environment comes from TASKER_ENV."""
import os
import tomllib
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
DEFAULT_ENV = "dev"
MAX_BACKOFF = 300


def env() -> str:
    return os.environ.get("TASKER_ENV", DEFAULT_ENV)


def load(name: str | None = None) -> dict:
    with open(ROOT / "config" / f"{name or env()}.toml", "rb") as f:
        return tomllib.load(f)
