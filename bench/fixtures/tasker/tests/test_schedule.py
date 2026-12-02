import unittest
from datetime import datetime

from tasker.jobs import Job
from tasker.schedule import next_run


class ScheduleTest(unittest.TestCase):
    def test_between_runs(self):
        job = Job("j", 3600)
        self.assertEqual(next_run(job, datetime(2026, 1, 1, 10, 30)), datetime(2026, 1, 1, 11, 0))

    def test_exactly_on_a_run(self):
        job = Job("j", 3600)
        # strictly after now: the next one, not now
        self.assertEqual(next_run(job, datetime(2026, 1, 1, 10, 0)), datetime(2026, 1, 1, 11, 0))


if __name__ == "__main__":
    unittest.main()
