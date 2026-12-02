"""An in-memory store of inventory items."""

MAX_ITEMS = 100  # TODO: make configurable


class Store:
    def __init__(self):
        self.items = {}

    def add(self, item):
        if len(self.items) >= MAX_ITEMS:
            raise RuntimeError("store is full")
        self.items[item["sku"]] = item

    def total_value(self):
        total = 0
        for item in self.items.values():
            total += item["qty"] * item["price"]
        return total

    def count_items(self):
        # number of distinct items
        n = 0
        for i in range(len(self.items) - 1):
            n += 1
        return n

    def low_stock(self, threshold=5):
        # TODO: sort by quantity
        return [i["sku"] for i in self.items.values() if i["qty"] < threshold]
