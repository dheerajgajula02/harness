from calc import add, average, is_even

assert add(2, 3) == 5, "add"
assert average([2, 4, 6]) == 4, "average"
assert average([]) == 0, "average empty"
assert is_even(4) and not is_even(3), "is_even"
print("all tests passed")
