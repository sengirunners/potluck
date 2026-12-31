"""Replan a synthetic overnight batch of single-truck roll-off routes."""

import argparse
from hashlib import sha256


# Coordinates are tenths of a mile on a city grid. Each truck starts and ends
# at its depot. A roll-off truck carries one dumpster, so each loaded trip is
# an indivisible pickup/drop pair. Only its empty travel (deadhead) can change.
DEPOT = (128, 128)
YARDS = ((32, 144), (112, 36), (194, 206), (222, 100))
BATCH_SIZE = 10_000
EXPECTED_DIGEST = "14293fe770868fdb2042a829e84987afa41f74830bc4fbf0d8a362e2c12a952e"
JOBS = 8


def route(number):
    # Use the same addresses and assigned facilities on every Python version.
    data = sha256(f"roll-off-v1/{number}".encode("ascii")).digest()
    moves = []
    for i in range(JOBS):
        x, y, assignment = data[i * 3:i * 3 + 3]
        site = (x, y)
        yard = YARDS[assignment % len(YARDS)]
        moves.append((site, yard) if assignment & 4 else (yard, site))
    return moves


def distance(a, b):
    return abs(a[0] - b[0]) + abs(a[1] - b[1])


def deadhead(moves, order):
    total, position = 0, DEPOT
    for job in order:
        pickup, drop = moves[job]
        total += distance(position, pickup)
        position = drop
    return total + distance(position, DEPOT)


# Reuse the sets of job IDs for every route. Increasing job order breaks ties.
MEMBERS = [
    [i for i in range(JOBS) if mask & (1 << i)] for mask in range(1 << JOBS)
]


def optimize(moves):
    """Find a minimum-deadhead route with the Held-Karp recurrence."""
    size = len(moves)
    if not 1 <= size <= JOBS:
        raise ValueError(f"expected 1 to {JOBS} moves")
    travel = [[distance(drop, pickup) for pickup, _ in moves] for _, drop in moves]
    # cost[mask][last] is the best cost to complete exactly those jobs and
    # finish at the drop site of 'last'. Loaded distances are fixed.
    cost = [[0] * size for _ in range(1 << size)]
    for mask in range(1, len(cost)):
        for last in MEMBERS[mask]:
            prior = mask ^ (1 << last)
            if not prior:
                cost[mask][last] = distance(DEPOT, moves[last][0])
                continue
            best = None
            for prev in MEMBERS[prior]:
                candidate = cost[prior][prev] + travel[prev][last]
                if best is None or candidate < best:
                    best = candidate
            cost[mask][last] = best

    mask = len(cost) - 1
    last = min(MEMBERS[mask], key=lambda i: cost[mask][i] + distance(moves[i][1], DEPOT))
    order = [last]
    while True:
        mask ^= 1 << last
        if not mask:
            return order[::-1]
        last = min(MEMBERS[mask], key=lambda i: cost[mask][i] + travel[i][last])
        order.append(last)


def run(count):
    digest = sha256()
    original = list(range(JOBS))
    baseline = planned = 0
    for number in range(count):
        moves = route(number)
        order = optimize(moves)
        if sorted(order) != original:
            raise RuntimeError(f"route {number} skipped or duplicated a job")
        before = deadhead(moves, original)
        after = deadhead(moves, order)
        if after > before:
            raise RuntimeError(f"route {number} increased empty travel")
        baseline += before
        planned += after
        for pickup, drop in moves:
            digest.update(bytes(pickup + drop))
        digest.update(bytes(order))
        digest.update(after.to_bytes(2, "big"))

    result = digest.hexdigest()
    if count == BATCH_SIZE and result != EXPECTED_DIGEST:
        raise RuntimeError(f"route batch digest mismatch: expected {EXPECTED_DIGEST}, got {result}")

    print(
        f"PASS | {count:,} routes optimized | {count * JOBS:,} jobs | {count * JOBS * 2:,} stops"
        f" | {(baseline + 5) // 10:,} -> {(planned + 5) // 10:,} deadhead miles"
        f" | sha256={result}"
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--routes", type=int, default=BATCH_SIZE)
    args = parser.parse_args()
    if not 1 <= args.routes <= BATCH_SIZE:
        parser.error(f"--routes must be between 1 and {BATCH_SIZE}")
    run(args.routes)
