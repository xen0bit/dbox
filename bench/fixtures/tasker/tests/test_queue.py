import unittest

from tasker.jobs import Job
from tasker.queue import order


class QueueTest(unittest.TestCase):
    def test_priority_then_name(self):
        jobs = [Job("b", 60, 1), Job("a", 60, 1), Job("c", 60, 3)]
        self.assertEqual([j.name for j in order(jobs)], ["c", "a", "b"])


if __name__ == "__main__":
    unittest.main()
