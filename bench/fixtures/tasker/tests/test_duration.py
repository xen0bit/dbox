import unittest

from tasker.duration import format_duration, parse_duration


class DurationTest(unittest.TestCase):
    def test_units(self):
        self.assertEqual(parse_duration("90s"), 90)
        self.assertEqual(parse_duration("5m"), 300)
        self.assertEqual(parse_duration("2h"), 7200)

    def test_format(self):
        self.assertEqual(format_duration(7200), "2h")
        self.assertEqual(format_duration(45), "45s")


if __name__ == "__main__":
    unittest.main()
