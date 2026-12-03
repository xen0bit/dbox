"""Routes for /orders."""

from app import db

PREFIX = "/orders"


def list_orders():
    return {"items": db.rows("orders")}


def get_order(id):
    item = db.row("orders", id)
    if item is None:
        return {"error": "not found"}, 404
    return item
