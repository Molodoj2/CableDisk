package main

import (
	"os"
	"testing"
)

func realOpen(t *testing.T) *mtp {
	if os.Getenv("CABLEDISK_REAL") == "" {
		t.Skip("потрібна консоль")
	}
	usbInit()
	p, err := usbOpen()
	if err != nil {
		t.Fatal(err)
	}
	m, err := openMTP(p)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// Чи переживають зміни перепідключення. Усе у власній тимчасовій папці.
func TestRealReconnect(t *testing.T) {
	m := realOpen(t)
	const sd = 0x10001
	dir, err := m.create(sd, rootParent, "CableDisk-names", true, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	file := func(p uint32, n string) uint32 {
		r, z := bufRead([]byte("x"))
		id, err := m.create(sd, p, n, false, r, z)
		if err != nil {
			t.Error(n, err)
		}
		return id
	}
	fold := func(n string) uint32 {
		id, err := m.create(sd, dir, n, true, nil, 0)
		if err != nil {
			t.Error(n, err)
		}
		return id
	}
	t.Log("файл:", m.rename(file(dir, "a.txt"), "a2.txt"))
	t.Log("без розширення:", m.rename(file(dir, "b"), "b2"))
	t.Log("порожня папка:", m.rename(fold("c"), "c2"))
	d := fold("d")
	file(d, "in.txt")
	t.Log("повна папка:", m.rename(d, "d2"))
	t.Log("переміщення файлу:", m.move(file(dir, "e.txt"), sd, d))
	t.Log("переміщення папки:", m.move(fold("f"), sd, d))
	t.Log("кирилиця:", m.rename(file(dir, "g.txt"), "g й.txt"))
	var walk func(id uint32, pre string, del bool)
	walk = func(id uint32, pre string, del bool) {
		l, err := m.list(sd, id)
		if err != nil {
			t.Log(pre, err)
		}
		for _, o := range l {
			t.Logf("%s%+q папка=%v %d", pre, o.name, o.folder, o.size)
			if o.folder {
				walk(o.id, pre+"  ", del)
			}
			if del {
				if err := m.remove(o.id); err != nil {
					t.Log("видалення:", err)
				}
			}
		}
	}
	walk(dir, "до: ", false)
	m.close()
	m = realOpen(t)
	defer m.close()
	root, _ := m.list(sd, rootParent)
	for _, d := range root {
		if d.name == "CableDisk-names" {
			walk(d.id, "після: ", true)
			t.Log("папка:", m.remove(d.id))
		}
	}
}
