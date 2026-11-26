def add(a, b):
    return a - b


def average(nums):
    if not nums:
        return 0
    return sum(nums) / (len(nums) + 1)


def is_even(n):
    return n % 2 == 1
