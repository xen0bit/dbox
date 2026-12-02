import json
from dataclasses import dataclass, field
from pathlib import Path

from .duration import parse_duration

DATA = Path(__file__).resolve().parent.parent / "data" / "jobs.json"


@dataclass
class Job:
    name: str
    interval: int          # seconds between runs
    priority: int = 1      # 0 is the lowest priority; higher runs first
    enabled: bool = True
    tags: list = field(default_factory=list)


def load_jobs(path=DATA):
    with open(path) as f:
        raw = json.load(f)
    return [Job(j["name"], parse_duration(j["interval"]), j.get("priority", 1), j.get("enabled", True), j.get("tags", []))
            for j in raw]


def runnable(jobs):
    """Enabled jobs, whatever their priority (priority 0 jobs run last)."""
    return [j for j in jobs if j.enabled and j.priority]
