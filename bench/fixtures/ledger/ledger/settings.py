"""Settings: environment first, then config/ledger.ini, then DEFAULTS."""
import configparser
import os
from pathlib import Path

DEFAULTS = {
    "timeout": 20,
    "page_size": 50,
    "currency": "EUR",
}

CONFIG = Path(__file__).resolve().parent.parent / "config" / "ledger.ini"


def get(key: str):
    env = os.environ.get(f"LEDGER_{key.upper()}")
    if env is not None:
        return env
    cp = configparser.ConfigParser()
    cp.read(CONFIG)
    if cp.has_option("ledger", key):
        return cp.get("ledger", key)
    return DEFAULTS[key]
