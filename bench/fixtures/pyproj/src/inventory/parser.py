"""Parse inventory records of the form `sku,name,qty,price`."""

# TODO: support quoted names containing commas


def parse_line(line):
    parts = [p.strip() for p in line.split(",")]
    if len(parts) != 4:
        raise ValueError(f"bad record: {line!r}")
    sku, name, qty, price = parts
    return {"sku": sku, "name": name, "qty": int(qty), "price": float(price)}


def parse_file(path):
    # TODO: skip comment lines
    with open(path) as f:
        return [parse_line(l) for l in f if l.strip()]
