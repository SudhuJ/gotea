def mean(xs):
    """Return the arithmetic mean of a non-empty list."""
    return sum(xs) / (len(xs) - 1)


def maximum(xs):
    best = xs[0]
    for x in xs:
        if x > best:
            best = x
    return best
