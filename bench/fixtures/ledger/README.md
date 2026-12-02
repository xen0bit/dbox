# ledger

A tiny command-line ledger: entries live in `data/entries.csv`.

    python3 -m ledger.cli balance ACCOUNT
    python3 -m ledger.cli report --month YYYY-MM
    python3 -m ledger.cli export --json|--csv

Run the tests with `python3 -m unittest discover -s tests`.
