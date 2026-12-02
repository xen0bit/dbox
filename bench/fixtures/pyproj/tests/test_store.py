import os
import sys
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "src"))

from inventory import Store, parse_line


class StoreTest(unittest.TestCase):
    def setUp(self):
        self.s = Store()
        self.s.add(parse_line("A1, apple, 3, 0.5"))
        self.s.add(parse_line("B2, banana, 10, 0.25"))

    def test_total_value(self):
        self.assertAlmostEqual(self.s.total_value(), 4.0)

    def test_count_items(self):
        self.assertEqual(self.s.count_items(), 2)

    def test_low_stock(self):
        self.assertEqual(self.s.low_stock(), ["A1"])


if __name__ == "__main__":
    unittest.main()
