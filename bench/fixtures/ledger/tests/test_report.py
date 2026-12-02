import unittest

from ledger.models import Entry
from ledger.report import monthly_summary


class ReportTest(unittest.TestCase):
    def test_top_n(self):
        es = [Entry("2026-01-01", f"acc{i}", float(i)) for i in range(1, 6)]
        self.assertEqual([a for a, _ in monthly_summary(es, "2026-01")], ["acc5", "acc4", "acc3"])


if __name__ == "__main__":
    unittest.main()
