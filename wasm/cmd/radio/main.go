// SPDX-License-Identifier: AGPL-3.0-or-later
// dmr-web - A DMR radio in the browser
// Copyright (C) 2026 Jacob McSwain
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program. If not, see <https://www.gnu.org/licenses/>.
//
// The source code is available at <https://github.com/USA-RedDragon/dmr-web>

//go:build js && wasm

// Command radio is the WebAssembly side of the dmr-web worker. It sets the
// global dmrweb object, whose functions drive a radio.Radio with the time
// that the worker passes, and calls back into the worker for packets,
// events and audio.
package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
	"syscall/js"
	"time"

	"github.com/USA-RedDragon/dmr-web/wasm/ambe"
	"github.com/USA-RedDragon/dmr-web/wasm/radio"
	"github.com/USA-RedDragon/dmrgo/v2/enums"
	"github.com/USA-RedDragon/dmrgo/v2/location"
	"github.com/USA-RedDragon/dmrgo/v2/sms"
	"github.com/USA-RedDragon/dmrgo/v2/vocoder"
	"github.com/USA-RedDragon/dmrgo/v2/vocoder/codec2"
)

var errNoRadio = errors.New("dmrweb: not started")

type bridge struct {
	r      *radio.Radio
	ambe   *ambe.Module
	choice radio.Vocoder
	send   js.Value
	event  js.Value
	audio  js.Value
	pcm    []int16
	raw    []byte
	out    []byte
	funcs  []js.Func
}

func main() {
	b := &bridge{}
	obj := js.Global().Get("Object").New()
	b.export(obj, "start", b.start)
	b.export(obj, "stop", b.stop)
	b.export(obj, "packet", b.onPacket)
	b.export(obj, "tick", b.tick)
	b.export(obj, "ptt", b.ptt)
	b.export(obj, "frame", b.frame)
	b.export(obj, "loadAmbe", b.loadAmbe)
	b.export(obj, "removeAmbe", b.removeAmbe)
	b.export(obj, "setVocoder", b.setVocoder)
	b.export(obj, "sendText", b.sendText)
	b.export(obj, "check", b.check)
	b.export(obj, "requestLocation", b.requestLocation)
	b.export(obj, "setLocation", b.setLocation)
	b.export(obj, "setLocationServer", b.setLocationServer)
	b.export(obj, "setReporting", b.setReporting)
	b.export(obj, "reportLocation", b.reportLocation)
	b.export(obj, "sendData", b.sendData)
	js.Global().Set("dmrweb", obj)
	select {}
}

func (b *bridge) export(obj js.Value, name string, f func(args []js.Value) any) {
	fn := js.FuncOf(func(_ js.Value, args []js.Value) any {
		return f(args)
	})
	b.funcs = append(b.funcs, fn)
	obj.Set(name, fn)
}

func at(v js.Value) time.Duration {
	ms := v.Float()
	if math.IsNaN(ms) || ms < 0 {
		return 0
	}
	return time.Duration(ms * float64(time.Millisecond))
}

func arg(args []js.Value, i int) js.Value {
	if i < len(args) {
		return args[i]
	}
	return js.Undefined()
}

func result(err error) js.Value {
	o := js.Global().Get("Object").New()
	o.Set("ok", err == nil)
	if err != nil {
		o.Set("error", err.Error())
	}
	return o
}

func (b *bridge) deadline() any {
	if b.r == nil {
		return -1
	}
	d, ok := b.r.Deadline()
	if !ok {
		return -1
	}
	return float64(d) / float64(time.Millisecond)
}

func vocoderOf(s string) radio.Vocoder {
	switch s {
	case "codec2":
		return radio.VocoderCodec2
	case "ambe":
		return radio.VocoderAMBE
	default:
		return radio.VocoderAuto
	}
}

func (b *bridge) codecs() radio.Codecs {
	c := radio.Codecs{
		Codec2: func() (vocoder.Codec, error) {
			c, err := codec2.New(nil)
			if err != nil {
				return nil, fmt.Errorf("codec2: %w", err)
			}
			return c, nil
		},
	}
	if m := b.ambe; m != nil {
		c.AMBE = func() (vocoder.Codec, error) { return m.New() }
	}
	return c
}

func (b *bridge) start(args []js.Value) any {
	cfg, cb := arg(args, 0), arg(args, 1)
	if cfg.Type() != js.TypeObject || cb.Type() != js.TypeObject {
		return result(errors.New("dmrweb: start needs a config and callbacks"))
	}
	if b.r != nil {
		b.r.Close(at(arg(args, 2)))
	}
	b.send, b.event, b.audio = cb.Get("send"), cb.Get("event"), cb.Get("audio")
	b.choice = vocoderOf(cfg.Get("vocoder").String())
	r, err := radio.New(&radio.Config{
		Hotspot:  id(cfg.Get("hotspot")),
		RadioID:  id(cfg.Get("radioId")),
		Password: []byte(cfg.Get("password").String()),
		Callsign: cfg.Get("callsign").String(),
		Options:  stringOr(cfg.Get("options")),
		Jitter:   time.Duration(cfg.Get("jitterMs").Int()) * time.Millisecond,
		Codecs:   b.codecs(),
		Vocoder:  b.choice,
		ARS:      cfg.Get("ars").Truthy(),
		Listen:   cfg.Get("listen").Truthy(),

		LocationServer: id(cfg.Get("locationServer")),
	}, b)
	if err != nil {
		b.r = nil
		return result(err)
	}
	b.r = r
	return result(nil)
}

func id(v js.Value) uint32 {
	if v.Type() != js.TypeNumber {
		return 0
	}
	n := v.Int()
	if n < 0 || n > math.MaxUint32 {
		return 0
	}
	return uint32(n)
}

func stringOr(v js.Value) string {
	if v.Type() == js.TypeString {
		return v.String()
	}
	return ""
}

func (b *bridge) stop(args []js.Value) any {
	if b.r != nil {
		b.r.Close(at(arg(args, 0)))
		b.r = nil
	}
	return result(nil)
}

func (b *bridge) onPacket(args []js.Value) any {
	if b.r == nil {
		return -1
	}
	p := arg(args, 1)
	buf := make([]byte, p.Length())
	js.CopyBytesToGo(buf, p)
	b.r.Packet(at(arg(args, 0)), buf)
	return b.deadline()
}

func (b *bridge) tick(args []js.Value) any {
	if b.r == nil {
		return -1
	}
	b.r.Tick(at(arg(args, 0)))
	return b.deadline()
}

func (b *bridge) ptt(args []js.Value) any {
	if b.r == nil {
		return result(errNoRadio)
	}
	now := at(arg(args, 0))
	if !arg(args, 1).Bool() {
		b.r.StopTransmit(now)
		return result(nil)
	}
	err := b.r.StartTransmit(now, arg(args, 2).Int(), arg(args, 3).Bool(), id(arg(args, 4)))
	return result(err)
}

func (b *bridge) frame(args []js.Value) any {
	if b.r == nil {
		return result(errNoRadio)
	}
	p := arg(args, 0)
	n := p.Length()
	bytes := js.Global().Get("Uint8Array").New(p.Get("buffer"), p.Get("byteOffset"), 2*n)
	if cap(b.raw) < 2*n {
		b.raw = make([]byte, 2*n)
		b.pcm = make([]int16, n)
	}
	b.raw, b.pcm = b.raw[:2*n], b.pcm[:n]
	js.CopyBytesToGo(b.raw, bytes)
	for i := range n {
		b.pcm[i] = int16(binary.LittleEndian.Uint16(b.raw[2*i:]))
	}
	return result(b.r.Frame(b.pcm))
}

func (b *bridge) loadAmbe(args []js.Value) any {
	p := arg(args, 0)
	buf := make([]byte, p.Length())
	js.CopyBytesToGo(buf, p)
	m, err := ambe.Load(buf)
	if err == nil {
		err = m.SelfTest()
	}
	if err != nil {
		return result(err)
	}
	b.ambe = m
	if b.r != nil {
		b.r.SetAMBE(b.codecs().AMBE)
	}
	o := result(nil)
	o.Set("version", m.Version())
	return o
}

func (b *bridge) removeAmbe([]js.Value) any {
	b.ambe = nil
	if b.r != nil {
		b.r.SetAMBE(nil)
	}
	return result(nil)
}

func (b *bridge) setVocoder(args []js.Value) any {
	b.choice = vocoderOf(arg(args, 0).String())
	if b.r != nil {
		b.r.SetVocoder(b.choice)
	}
	o := result(nil)
	o.Set("transmit", radio.Transmit(b.choice, b.ambe != nil).String())
	return o
}

func formatOf(s string) sms.Format {
	switch s {
	case "tms":
		return sms.FormatTMS
	case "ip":
		return sms.FormatIP
	case "anytone":
		return sms.FormatAnyTone
	case "dd":
		return sms.FormatDefinedData
	case "hytera":
		return sms.FormatHytera
	default:
		return 0
	}
}

func formatKey(name string) string {
	for _, k := range []string{"tms", "ip", "anytone", "dd", "hytera"} {
		if f := formatOf(k); f.String() == name {
			return k
		}
	}
	return name
}

func checkOf(s string) radio.Check {
	switch s {
	case "radioCheck":
		return radio.CheckRadio
	case "callAlert":
		return radio.CheckCallAlert
	case "presence":
		return radio.CheckPresence
	default:
		return 0
	}
}

func (b *bridge) sendText(args []js.Value) any {
	if b.r == nil {
		return result(errNoRadio)
	}
	err := b.r.SendText(at(arg(args, 0)), id(arg(args, 1)), arg(args, 2).Int(), arg(args, 3).Bool(), id(arg(args, 4)), formatOf(stringOr(arg(args, 5))), stringOr(arg(args, 6)))
	o := result(err)
	o.Set("deadline", b.deadline())
	return o
}

func (b *bridge) check(args []js.Value) any {
	if b.r == nil {
		return result(errNoRadio)
	}
	err := b.r.CheckRadio(at(arg(args, 0)), id(arg(args, 1)), arg(args, 2).Int(), checkOf(stringOr(arg(args, 3))), id(arg(args, 4)))
	o := result(err)
	o.Set("deadline", b.deadline())
	return o
}

func (b *bridge) requestLocation(args []js.Value) any {
	if b.r == nil {
		return result(errNoRadio)
	}
	err := b.r.RequestLocation(at(arg(args, 0)), id(arg(args, 1)), arg(args, 2).Int(), id(arg(args, 3)))
	o := result(err)
	o.Set("deadline", b.deadline())
	return o
}

func (b *bridge) setLocation(args []js.Value) any {
	if b.r == nil {
		return result(errNoRadio)
	}
	p := arg(args, 0)
	here := radio.Here{}
	if p.Type() == js.TypeObject {
		here.Valid = true
		here.Latitude = p.Get("latitude").Float()
		here.Longitude = p.Get("longitude").Float()
		here.Radius = numberOr(p.Get("accuracy"))
		if v := p.Get("speed"); v.Type() == js.TypeNumber && !math.IsNaN(v.Float()) {
			here.Speed, here.HasSpeed = v.Float(), true
		}
		if v := p.Get("heading"); v.Type() == js.TypeNumber && !math.IsNaN(v.Float()) {
			here.Course, here.HasCourse = v.Float(), true
		}
		if v := p.Get("at"); v.Type() == js.TypeNumber {
			here.At = time.UnixMilli(int64(v.Float()))
		}
	}
	b.r.SetLocation(here, arg(args, 1).Truthy())
	o := result(nil)
	o.Set("deadline", b.deadline())
	return o
}

func (b *bridge) setLocationServer(args []js.Value) any {
	if b.r == nil {
		return result(errNoRadio)
	}
	err := b.r.SetLocationServer(at(arg(args, 0)), id(arg(args, 1)))
	o := result(err)
	o.Set("deadline", b.deadline())
	return o
}

func (b *bridge) setReporting(args []js.Value) any {
	if b.r == nil {
		return result(errNoRadio)
	}
	b.r.SetReporting(at(arg(args, 0)), time.Duration(numberOr(arg(args, 1)))*time.Millisecond)
	o := result(nil)
	o.Set("deadline", b.deadline())
	return o
}

func (b *bridge) reportLocation(args []js.Value) any {
	if b.r == nil {
		return result(errNoRadio)
	}
	err := b.r.ReportLocation(at(arg(args, 0)))
	o := result(err)
	o.Set("deadline", b.deadline())
	return o
}

func sapOf(s string) enums.SAP {
	switch s {
	case "ip":
		return enums.SAPIPBasedPacketData
	case "short":
		return enums.SAPShortData
	default:
		return enums.SAPProprietaryPacketData
	}
}

func rateOf(s string) enums.DataType {
	switch s {
	case "3/4":
		return enums.DataTypeRate34
	case "1":
		return enums.DataTypeRate1
	default:
		return enums.DataTypeRate12
	}
}

func (b *bridge) sendData(args []js.Value) any {
	if b.r == nil {
		return result(errNoRadio)
	}
	src := arg(args, 8)
	payload := make([]byte, src.Get("length").Int())
	js.CopyBytesToGo(payload, src)
	err := b.r.SendData(at(arg(args, 0)), id(arg(args, 1)), arg(args, 2).Int(), arg(args, 3).Bool(), id(arg(args, 4)), arg(args, 5).Bool(), sapOf(stringOr(arg(args, 6))), rateOf(stringOr(arg(args, 7))), payload)
	o := result(err)
	o.Set("deadline", b.deadline())
	return o
}

func numberOr(v js.Value) float64 {
	if v.Type() != js.TypeNumber || math.IsNaN(v.Float()) {
		return 0
	}
	return v.Float()
}

func fixObject(f *location.Fix) js.Value {
	o := js.Global().Get("Object").New()
	o.Set("format", strings.ToLower(f.Format.String()))
	o.Set("valid", f.Valid)
	if f.HasRadius {
		o.Set("accuracy", f.Radius)
	}
	if f.HasSpeed {
		o.Set("speed", f.Speed)
	}
	if f.HasCourse {
		o.Set("heading", f.Course)
	}
	if f.HasAltitude {
		o.Set("altitude", f.Altitude)
	}
	if f.HasTime {
		t := time.Date(int(f.Year), time.Month(f.Month), int(f.Day), int(f.Hour), int(f.Minute), int(f.Second), 0, time.UTC)
		o.Set("at", float64(t.UnixMilli()))
	}
	if f.HasResult {
		o.Set("result", f.Result)
	}
	return o
}

// Send passes a datagram to the worker.
func (b *bridge) Send(p []byte) {
	a := js.Global().Get("Uint8Array").New(len(p))
	js.CopyBytesToJS(a, p)
	b.send.Invoke(a)
}

// Event passes an event to the worker as a plain object.
func (b *bridge) Event(e *radio.Event) {
	o := js.Global().Get("Object").New()
	o.Set("kind", e.Kind.String())
	o.Set("slot", e.Slot)
	o.Set("group", e.Group)
	o.Set("target", e.Target)
	o.Set("source", e.Source)
	o.Set("fid", e.FID)
	o.Set("vocoder", e.Vocoder.String())
	o.Set("text", e.Text)
	o.Set("latitude", e.Latitude)
	o.Set("longitude", e.Longitude)
	o.Set("reason", e.Reason)
	o.Set("id", e.ID)
	o.Set("format", formatKey(e.Format))
	o.Set("elapsedMs", float64(e.Elapsed)/float64(time.Millisecond))
	if e.Err != nil {
		o.Set("error", e.Err.Error())
	}
	if e.Kind == radio.EventFix {
		o.Set("latitude", e.Fix.Latitude)
		o.Set("longitude", e.Fix.Longitude)
		o.Set("fix", fixObject(&e.Fix))
	}
	if e.Kind == radio.EventStats && b.r != nil {
		st := b.r.Stats()
		so := js.Global().Get("Object").New()
		so.Set("roundTripMs", float64(st.RoundTrip)/float64(time.Millisecond))
		so.Set("bursts", st.Bursts)
		so.Set("lost", st.Lost)
		so.Set("late", st.Late)
		so.Set("frameErrors", st.FrameErrors)
		so.Set("concealed", st.Concealed)
		so.Set("codecs", st.Codecs)
		o.Set("stats", so)
	}
	b.event.Invoke(o)
}

// Audio passes decoded PCM of a slot to the worker.
func (b *bridge) Audio(slot int, pcm []int16) {
	if cap(b.out) < 2*len(pcm) {
		b.out = make([]byte, 2*len(pcm))
	}
	b.out = b.out[:2*len(pcm)]
	for i, s := range pcm {
		binary.LittleEndian.PutUint16(b.out[2*i:], uint16(s))
	}
	a := js.Global().Get("Int16Array").New(len(pcm))
	js.CopyBytesToJS(js.Global().Get("Uint8Array").New(a.Get("buffer")), b.out)
	b.audio.Invoke(slot, a)
}
