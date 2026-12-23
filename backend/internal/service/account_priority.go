package service

import "slices"

func hasMultipleAccountPriorities(accounts []Account) bool {
	for i := 1; i < len(accounts); i++ {
		if accounts[i].Priority != accounts[0].Priority {
			return true
		}
	}
	return false
}

// accountPriorityTiers preserves the input order within each priority. Callers
// treat the slices as read-only, since the list may be a shared snapshot.
func accountPriorityTiers(accounts []Account) [][]Account {
	if len(accounts) == 0 {
		return nil
	}
	if !hasMultipleAccountPriorities(accounts) {
		return [][]Account{accounts}
	}
	counts := make(map[int]int)
	var priorities []int
	for i := range accounts {
		priority := accounts[i].Priority
		if counts[priority] == 0 {
			priorities = append(priorities, priority)
		}
		counts[priority]++
	}
	slices.Sort(priorities)
	tiers := make([][]Account, len(priorities))
	for i, priority := range priorities {
		tiers[i] = make([]Account, 0, counts[priority])
		counts[priority] = i
	}
	for i := range accounts {
		index := counts[accounts[i].Priority]
		tiers[index] = append(tiers[index], accounts[i])
	}
	return tiers
}
