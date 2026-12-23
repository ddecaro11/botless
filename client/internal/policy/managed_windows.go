package policy

import "golang.org/x/sys/windows/registry"

// Managed reads HKLM and HKCU\Software\Policies\Botless, which group policy
// and Intune write and users cannot.
func Managed() Policy {
	var p Policy
	for _, root := range []registry.Key{registry.LOCAL_MACHINE, registry.CURRENT_USER} {
		k, err := registry.OpenKey(root, `Software\Policies\Botless`, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		m := map[string]any{}
		names, _ := k.ReadValueNames(0)
		for _, n := range names {
			if s, _, err := k.GetStringValue(n); err == nil {
				m[n] = s
			} else if v, _, err := k.GetIntegerValue(n); err == nil {
				m[n] = float64(v)
			} else if l, _, err := k.GetStringsValue(n); err == nil {
				m[n] = l
			}
		}
		k.Close()
		p = Merge(p, parse(m))
	}
	return p
}
