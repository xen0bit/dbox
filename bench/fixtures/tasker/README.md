# tasker

A small job scheduler. Jobs are defined in `data/jobs.json`; settings come
from `config/<env>.toml` where the environment is chosen by `TASKER_ENV`.

    python3 -m tasker.cli list
    python3 -m tasker.cli plan
    python3 -m tasker.cli next JOB      # TASKER_NOW=YYYY-MM-DDTHH:MM pins the clock

Tests: `python3 -m unittest discover -s tests`
