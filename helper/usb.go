package main

/*
#cgo CFLAGS: -I/opt/homebrew/include/libusb-1.0
#cgo LDFLAGS: /opt/homebrew/lib/libusb-1.0.a -framework IOKit -framework CoreFoundation -framework Security
#include <libusb.h>
*/
import "C"

import (
	"errors"
	"fmt"
	"unsafe"
)

// Транспорт MTP поверх libusb. Шукає лише пристрої Nintendo (057e).

const nintendo = 0x057e

var (
	errNone = errors.New(T("Switch не під’єднано"))
	errWait = errors.New(T("Switch під’єднано, але MTP не запущено"))
	errBusy = errors.New(T("Switch зайнятий іншою програмою"))
)

type usbPipe struct {
	h       *C.libusb_device_handle
	iface   C.int
	in, out C.uchar
	maxPkt  int
	bus     C.uint8_t
	addr    C.uint8_t
	wait    int
}

var usbCtx *C.libusb_context

func usbInit() error {
	if r := C.libusb_init(&usbCtx); r != 0 {
		return usbErr("init", r)
	}
	return nil
}

func usbErr(op string, r C.int) error {
	return fmt.Errorf("usb %s: %s", op, C.GoString(C.libusb_error_name(r)))
}

type usbHit struct {
	iface, alt C.int
	in, out    C.uchar
	pkt        int
}

// mtpInterface повертає інтерфейс із двома bulk-каналами й одним interrupt.
func mtpInterface(dev *C.libusb_device) *usbHit {
	var cfg *C.struct_libusb_config_descriptor
	if C.libusb_get_active_config_descriptor(dev, &cfg) != 0 {
		if C.libusb_get_config_descriptor(dev, 0, &cfg) != 0 {
			return nil
		}
	}
	defer C.libusb_free_config_descriptor(cfg)
	for _, it := range unsafe.Slice(cfg._interface, int(cfg.bNumInterfaces)) {
		for _, a := range unsafe.Slice(it.altsetting, int(it.num_altsetting)) {
			if a.bInterfaceClass != 6 && a.bInterfaceClass != 0xff {
				continue
			}
			h := usbHit{iface: C.int(a.bInterfaceNumber), alt: C.int(a.bAlternateSetting)}
			intr := false
			for _, e := range unsafe.Slice(a.endpoint, int(a.bNumEndpoints)) {
				isIn := e.bEndpointAddress&0x80 != 0
				switch e.bmAttributes & 3 {
				case 2:
					if isIn {
						h.in, h.pkt = e.bEndpointAddress, int(e.wMaxPacketSize)
					} else {
						h.out = e.bEndpointAddress
					}
				case 3:
					intr = intr || isIn
				}
			}
			if h.in != 0 && h.out != 0 && intr {
				return &h
			}
		}
	}
	return nil
}

func eachNintendo(f func(dev *C.libusb_device, pid int) bool) {
	var list **C.libusb_device
	n := C.libusb_get_device_list(usbCtx, &list)
	if n < 0 {
		return
	}
	defer C.libusb_free_device_list(list, 1)
	for _, dev := range unsafe.Slice(list, int(n)) {
		var d C.struct_libusb_device_descriptor
		if C.libusb_get_device_descriptor(dev, &d) != 0 || d.idVendor != nintendo {
			continue
		}
		if !f(dev, int(d.idProduct)) {
			return
		}
	}
}

func usbOpen() (*usbPipe, error) {
	res := errNone
	var p *usbPipe
	eachNintendo(func(dev *C.libusb_device, pid int) bool {
		hit := mtpInterface(dev)
		if hit == nil {
			if pid == 0x2000 { // сама консоль, без MTP
				res = errWait
			}
			return true
		}
		var h *C.libusb_device_handle
		if r := C.libusb_open(dev, &h); r != 0 {
			res = usbErr("open", r)
			if r == C.LIBUSB_ERROR_ACCESS || r == C.LIBUSB_ERROR_BUSY {
				res = errBusy
			}
			return true
		}
		if r := C.libusb_claim_interface(h, hit.iface); r != 0 {
			C.libusb_close(h)
			res = usbErr("claim", r)
			if r == C.LIBUSB_ERROR_ACCESS || r == C.LIBUSB_ERROR_BUSY {
				res = errBusy
			}
			return true
		}
		if hit.alt != 0 {
			C.libusb_set_interface_alt_setting(h, hit.iface, hit.alt)
		}
		p = &usbPipe{h: h, iface: hit.iface, in: hit.in, out: hit.out, maxPkt: hit.pkt,
			bus: C.libusb_get_bus_number(dev), addr: C.libusb_get_device_address(dev)}
		return false
	})
	if p != nil {
		return p, nil
	}
	return nil, res
}

func (p *usbPipe) present() bool {
	ok := false
	eachNintendo(func(dev *C.libusb_device, _ int) bool {
		ok = C.libusb_get_bus_number(dev) == p.bus && C.libusb_get_device_address(dev) == p.addr
		return !ok
	})
	return ok
}

func (p *usbPipe) xfer(ep C.uchar, b []byte, ms int) (int, error) {
	var n C.int
	var ptr *C.uchar
	if len(b) > 0 {
		ptr = (*C.uchar)(unsafe.Pointer(&b[0]))
	}
	r := C.libusb_bulk_transfer(p.h, ep, ptr, C.int(len(b)), &n, C.uint(ms))
	if r != 0 {
		if r == C.LIBUSB_ERROR_PIPE {
			C.libusb_clear_halt(p.h, ep)
		}
		return int(n), usbErr("transfer", r)
	}
	return int(n), nil
}

func (p *usbPipe) Read(b []byte) (int, error)  { return p.xfer(p.in, b, 30000+p.wait) }
func (p *usbPipe) Write(b []byte) (int, error) { return p.xfer(p.out, b, 10000+p.wait) }
func (p *usbPipe) slow(on bool) {
	p.wait = 0
	if on {
		p.wait = 600000
	}
}
func (p *usbPipe) packet() int { return p.maxPkt }

func (p *usbPipe) Close() {
	C.libusb_release_interface(p.h, p.iface)
	C.libusb_close(p.h)
}
