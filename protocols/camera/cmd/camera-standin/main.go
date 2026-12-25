// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Command camera-standin is a network camera that is not there, for a rig: ONVIF over HTTP, streams over RTSP, and an
// answer to a search. It has a motor, two presets, two outputs, an input, and motion that comes and goes.
//
//	go run ./protocols/camera/cmd/camera-standin -http :8000 -rtsp :8554 -user admin -password secret -motion 10s \
//	  -main protocols/camera/standin/testdata/main.ivf -small protocols/camera/standin/testdata/small.ivf
//
// Without -main and -small the streams are described and have no video. A line tells when a viewer comes and goes.
// Another RTSP server on the same host can play in its place, with the paths /main and /small: -rtsp "" and its port in
// -rtsp-port.
package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/camera/standin"
)

func main() {
	var o standin.Options
	at := flag.String("http", ":8000", "where ONVIF and the snapshot answer")
	cert := flag.String("cert", "", "a certificate file (PEM): answer over HTTPS")
	key := flag.String("key", "", "the certificate's key file (PEM)")
	rtsp := flag.String("rtsp", ":8554", "where RTSP answers; empty: not at all")
	basic := flag.Bool("rtsp-basic", false, "RTSP asks for Basic in place of Digest")
	flag.IntVar(&o.RTSPPort, "rtsp-port", 0, "the port the stream addresses name (blank: -rtsp's)")
	flag.StringVar(&o.User, "user", "admin", "the account's user; empty: no sign-in")
	flag.StringVar(&o.Password, "password", "secret", "the account's password")
	flag.StringVar(&o.SignIn, "sign-in", "both", "digest, token or both")
	flag.StringVar(&o.Algorithm, "algorithm", "MD5", "the Digest's algorithm: MD5 or SHA-256")
	flag.IntVar(&o.LockAfter, "lock-after", 0, "lock the account after this many wrong sign-ins (0: never)")
	flag.DurationVar(&o.ClockOff, "clock-off", 0, "how far the camera's clock is off (-3h)")
	flag.StringVar(&o.WrongHost, "wrong-host", "", "the host:port the camera names itself by in its addresses")
	flag.BoolVar(&o.OldMedia, "old-media", false, "Media only, as cameras before Media2")
	flag.BoolVar(&o.Speaker, "speaker", false, "it has a loudspeaker, and tells what it hears")
	flag.BoolVar(&o.NoONVIF, "no-onvif", false, "ONVIF is switched off")
	flag.Func("rtsp-streams", "the stream server's paths with the size of each picture: /live/main=1920x1080,/live/sub=640x360", func(v string) error {
		for _, f := range strings.Split(v, ",") {
			path, size, _ := strings.Cut(strings.TrimSpace(f), "=")
			st := standin.Stream{Path: path}
			if _, err := fmt.Sscanf(size, "%dx%d", &st.Width, &st.Height); size != "" && err != nil {
				return err
			}
			o.Streams = append(o.Streams, st)
		}
		return nil
	})
	mainFilm := flag.String("main", "", "a film the main stream plays in a loop: H.264 (.h264, Annex B, without B pictures) or VP8 (.ivf)")
	smallFilm := flag.String("small", "", "the small stream's film")
	fps := flag.Float64("fps", 15, "the pictures a second of an H.264 film; a VP8 one has its own times")
	flag.BoolVar(&o.TellsPaths, "rtsp-tells-paths", false, "RTSP says that a path is not there before it asks for a sign-in")
	flag.BoolVar(&o.NoEvents, "no-events", false, "no events")
	flag.BoolVar(&o.NoMotor, "no-motor", false, "no motor")
	flag.BoolVar(&o.NoOutputs, "no-outputs", false, "no outputs")
	flag.BoolVar(&o.ViewerOnly, "viewer", false, "the account may look only")
	flag.StringVar(&o.MotionTopic, "motion-topic", "", "the topic motion is told by")
	every := flag.Duration("motion", 10*time.Second, "motion comes and goes at this pace (0: never)")
	find := flag.Bool("discovery", true, "answer searches (WS-Discovery)")
	flag.Parse()
	if o.RTSPPort == 0 {
		if _, p, err := net.SplitHostPort(*rtsp); err == nil {
			o.RTSPPort, _ = strconv.Atoi(p)
		}
	}
	for i, name := range []string{*mainFilm, *smallFilm} {
		if name == "" {
			continue
		}
		for len(o.Streams) <= i {
			o.Streams = append(o.Streams, standin.Stream{Path: []string{"/main", "/small"}[len(o.Streams)]})
		}
		f, err := standin.LoadFilm(name, *fps)
		if err != nil {
			log.Fatal(err)
		}
		o.Streams[i].Film = f
	}
	if *mainFilm != "" && len(o.Streams) == 1 {
		o.Streams = append(o.Streams, standin.Stream{Path: "/small"})
	}
	o.Say = func(what string) { fmt.Fprintln(os.Stderr, "camera-standin:", what) }
	c := standin.New(o)

	l, err := net.Listen("tcp", *at)
	if err != nil {
		log.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	fmt.Fprintf(os.Stderr, "camera-standin: ONVIF at port %d, user %q\n", port, o.User)
	if *rtsp != "" {
		r, err := net.Listen("tcp", *rtsp)
		if err != nil {
			log.Fatal(err)
		}
		go func() { log.Fatal(c.ServeRTSP(r, *basic)) }()
	}
	if *find {
		if s, err := net.ListenMulticastUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 3702}); err != nil {
			fmt.Fprintf(os.Stderr, "camera-standin: searches are not answered: %v\n", err)
		} else {
			go func() { log.Print(standin.ServeDiscovery(s, standin.DefaultFound(port))) }()
		}
	}
	if *every > 0 {
		go func() {
			for on := true; ; on = !on {
				time.Sleep(*every)
				c.SetMotion(on)
				c.SetInput(on)
			}
		}()
	}
	srv := &http.Server{Handler: c, ReadHeaderTimeout: 10 * time.Second}
	if *cert != "" {
		log.Fatal(srv.ServeTLS(l, *cert, *key))
	}
	log.Fatal(srv.Serve(l))
}
