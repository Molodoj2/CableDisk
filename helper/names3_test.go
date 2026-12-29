package main

import "testing"

func TestRealLook(t *testing.T) {
	m := realOpen(t)
	defer m.close()
	st, _ := m.storages()
	t.Log(st)
	root, err := m.list(sdStore, rootParent)
	t.Log(len(root), err)
	var walk func(id uint32, pre string)
	walk = func(id uint32, pre string) {
		l, err := m.list(sdStore, id)
		t.Log(pre, len(l), err)
		for _, o := range l {
			t.Logf("%s%+q id=%x папка=%v %d", pre, o.name, o.id, o.folder, o.size)
			if o.folder {
				walk(o.id, pre+"  ")
			}
		}
	}
	for _, d := range root {
		if len(d.name) > 9 && d.name[:9] == "CableDisk" {
			t.Logf("%s id=%x", d.name, d.id)
			walk(d.id, "  ")
		}
	}
}

func TestRealClean(t *testing.T) {
	m := realOpen(t)
	defer m.close()
	root, _ := m.list(sdStore, rootParent)
	for _, d := range root {
		if d.name == "CableDisk-names" {
			// приховані файли з кириличною назвою: дістаємось до них через ту саму назву
			for _, h := range []string{"9 й.txt", "g й.txt"} {
				r, z := bufRead([]byte("x"))
				id, err := m.create(sdStore, d.id, "t.txt", false, r, z)
				t.Log(h, "створення:", err, "назва:", m.rename(id, h), "видалення:", m.remove(id))
			}
			l, err := m.list(sdStore, d.id)
			for _, o := range l {
				t.Logf("лишилось %+q %v", o.name, m.remove(o.id))
			}
			t.Log("папка:", err, m.remove(d.id))
		}
	}
	root, _ = m.list(sdStore, rootParent)
	for _, d := range root {
		if d.name == "CableDisk-names" {
			t.Log("досі є")
		}
	}
}
