from .store import Store


def format_report(store: Store) -> str:
    lines = [f"{i['sku']:<8} {i['name']:<20} {i['qty']:>5}" for i in store.items.values()]
    lines.append(f"total value: {store.total_value():.2f}")
    return "\n".join(lines)
