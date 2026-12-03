"""Routes for /products."""

from app import db

PREFIX = "/products"


def list_products():
    return {"items": db.rows("products")}


def get_product(id):
    item = db.row("products", id)
    if item is None:
        return {"error": "not found"}, 404
    return item
