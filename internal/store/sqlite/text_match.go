package sqlite

func foldASCII(s string) string {
	for i := 0; i < len(s); i++ {
		if isUpperASCII(s[i]) {
			folded := []byte(s)
			for j := i; j < len(folded); j++ {
				if isUpperASCII(folded[j]) {
					folded[j] += 'a' - 'A'
				}
			}
			return string(folded)
		}
	}
	return s
}

func isUpperASCII(c byte) bool {
	return 'A' <= c && c <= 'Z'
}

func containsSQL(column string) string {
	return "instr(lower(" + column + "), ?) > 0"
}
