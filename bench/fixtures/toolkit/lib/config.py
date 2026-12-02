"""Read config/app.ini: python3 lib/config.py get SECTION KEY"""
import sys

PATH = "config/app.ini"


def load(path=PATH):
    data, section = {}, None
    for raw in open(path):
        line = raw.strip()
        if not line or line.startswith(";"):
            continue
        if line.startswith("["):
            section = line[1:-1]
            data[section] = {}
        else:
            key, value = line.split("=", 1)
            data[section][key.strip()] = value.strip()
    return data


def get(section, key):
    return load()[section][key]


if __name__ == "__main__":
    if len(sys.argv) == 4 and sys.argv[1] == "get":
        print(get(sys.argv[2], sys.argv[3]))
    else:
        print(__doc__)
        sys.exit(2)
