from .jobs import runnable


def order(jobs):
    """Run order: highest priority first, ties by name."""
    return sorted(runnable(jobs), key=lambda j: (-j.priority, j.name))


def by_tag(jobs, tag):
    return [j for j in jobs if tag in j.tags]


def heaviest(jobs):
    """The job that runs most often (smallest interval)."""
    return min(jobs, key=lambda j: j.interval)
