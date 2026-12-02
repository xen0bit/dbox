import unittest

from ledger.models import Entry
from ledger.store import Store


class StoreTest(unittest.TestCase):
    def setUp(self):
        self.s = Store([Entry("2026-01-01", "a", 10.0), Entry("2026-01-02", "a", -4.0), Entry("2026-01-03", "b", 1.0)])

    def test_total(self):
        self.assertEqual(self.s.total("a"), 6.0)

    def test_accounts(self):
        self.assertEqual(self.s.accounts(), ["a", "b"])


if __name__ == "__main__":
    unittest.main()
