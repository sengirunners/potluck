"""Truck assignments for a single day of roll-off service."""

from dataclasses import dataclass
from datetime import time


@dataclass(frozen=True)
class Job:
    truck: int
    address: str
    task: str
    start: time
    end: time


def conflicts(jobs, truck, start, end):
    for job in jobs:
        if job.truck != truck:
            continue
        if start < job.end and job.start < end:
            return True
    return False
