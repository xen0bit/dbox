import unittest

from ledger.money import fmt, round_cents


class MoneyTest(unittest.TestCase):
    def test_round_positive(self):
        self.assertEqual(round_cents(2.5), 2.5)

    def test_round_half_cent(self):
        self.assertEqual(round_cents(0.125), 0.13)

    def test_fmt(self):
        self.assertEqual(fmt(3.5), "3.50 EUR")


if __name__ == "__main__":
    unittest.main()
