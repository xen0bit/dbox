import argparse
import sys

from . import VERSION
from .export import write_export
from .money import fmt
from .report import format_summary, monthly_summary
from .store import Store


def cmd_balance(args, store):
    print(fmt(store.total(args.account)))


def cmd_report(args, store):
    print(format_summary(monthly_summary(store.entries, args.month), args.month))


def cmd_export(args, store):
    sys.stdout.write(write_export(store.entries, "json" if args.json else "csv"))


def main(argv=None):
    p = argparse.ArgumentParser(prog="ledger")
    p.add_argument("--version", action="version", version=VERSION)
    sub = p.add_subparsers(dest="cmd", required=True)
    b = sub.add_parser("balance")
    b.add_argument("account")
    b.set_defaults(func=cmd_balance)
    r = sub.add_parser("report")
    r.add_argument("--month", required=True)
    r.set_defaults(func=cmd_report)
    e = sub.add_parser("export")
    e.add_argument("--json", action="store_true")
    e.add_argument("--csv", action="store_true")
    e.set_defaults(func=cmd_export)
    args = p.parse_args(argv)
    args.func(args, Store())


if __name__ == "__main__":
    main()
