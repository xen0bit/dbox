import argparse
import os
from datetime import datetime

from . import __version__
from .duration import format_duration
from .jobs import load_jobs
from .queue import order
from .schedule import next_run


def now():
    pinned = os.environ.get("TASKER_NOW")
    return datetime.fromisoformat(pinned) if pinned else datetime.now()


def main(argv=None):
    p = argparse.ArgumentParser(prog="tasker")
    p.add_argument("--version", action="version", version=__version__)
    sub = p.add_subparsers(dest="cmd", required=True)
    sub.add_parser("list")
    sub.add_parser("plan")
    n = sub.add_parser("next")
    n.add_argument("job")
    args = p.parse_args(argv)
    jobs = load_jobs()
    if args.cmd == "list":
        for j in jobs:
            state = "on " if j.enabled else "off"
            print(f"{state} {j.name:<16} every {format_duration(j.interval):<5} prio {j.priority} {','.join(j.tags)}")
    elif args.cmd == "plan":
        for i, j in enumerate(order(jobs), 1):
            print(f"{i:>2}. {j.name}")
    elif args.cmd == "next":
        job = next(j for j in jobs if j.name == args.job)
        print(next_run(job, now()).isoformat(timespec="minutes"))


if __name__ == "__main__":
    main()
