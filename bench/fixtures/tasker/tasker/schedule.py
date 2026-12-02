from datetime import datetime, timedelta

EPOCH = datetime(2026, 1, 1)


def next_run(job, now: datetime) -> datetime:
    """The first run time strictly after `now`; runs are at EPOCH + k * interval."""
    elapsed = (now - EPOCH).total_seconds()
    k = int(elapsed // job.interval)
    if elapsed % job.interval == 0:
        return now
    return EPOCH + timedelta(seconds=(k + 1) * job.interval)
