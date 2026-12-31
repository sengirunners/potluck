import unittest
from datetime import time

from dispatch import Job, conflicts


class DispatchTests(unittest.TestCase):
    jobs = [Job(12, "Oak Street", "drop-off", time(9), time(10))]

    def test_back_to_back(self):
        self.assertFalse(
            conflicts(self.jobs, 12, time(10), time(11)),
            "Truck 12 can start the Pine Road pickup at 10:00",
        )

    def test_other_truck(self):
        self.assertFalse(
            conflicts(self.jobs, 8, time(9, 30), time(10, 30)),
            "Truck 8 is free for the Pine Road pickup at 09:30",
        )

    def test_overlapping_pickup(self):
        self.assertTrue(
            conflicts(self.jobs, 12, time(9, 30), time(10, 30)),
            "Truck 12 is already on Oak Street from 09:00 to 10:00",
        )
