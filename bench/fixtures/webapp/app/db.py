"""Tiny in-memory table store used by the routes."""

TABLES = {
    "users": [{"id": 1, "name": "ana"}, {"id": 2, "name": "raj"}],
    "orders": [{"id": 10, "user_id": 1, "total": 25.0}],
    "products": [{"id": 100, "name": "mug", "price": 9.5}],
}


def rows(table):
    return list(TABLES[table])


def row(table, id):
    for r in TABLES[table]:
        if r["id"] == id:
            return r
    return None
