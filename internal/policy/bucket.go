package policy

import "fmt"

func validateBucket(out map[string]any) (map[string]any, error) {
	users, ok := out["users"].(map[string]any)
	if !ok || len(users) != 1 {
		return nil, fmt.Errorf("Bucket requires exactly one connection user")
	}
	for name, value := range users {
		user, ok := value.(map[string]any)
		if !ok || !identifier.MatchString(name) || len(name) > 32 {
			return nil, fmt.Errorf("invalid bucket user")
		}
		for k, v := range user {
			if _, ok := v.(bool); k != "readonly" || !ok {
				return nil, fmt.Errorf("bucket users only accept boolean readonly")
			}
		}
	}
	if v, exists := out["locking"]; exists {
		if _, ok := v.(bool); !ok {
			return nil, fmt.Errorf("locking must be boolean")
		}
	} else {
		out["locking"] = false
	}
	return out, nil
}
