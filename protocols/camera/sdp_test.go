// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"strings"
	"testing"

	"github.com/mod-bee/modbee-fabric/protocols/camera/sps"
)

// The parameter sets are those three encoders made for pictures of these sizes.
func TestAStreamsDescription(t *testing.T) {
	video := "v=0\r\ns=x\r\nm=video 0 RTP/AVP 96\r\na=rtpmap:96 "
	for sdp, want := range map[string]string{
		video + "H264/90000\r\na=fmtp:96 packetization-mode=1;sprop-parameter-sets=Z2QAKKzZQHgCJ+XAWoCAgKAAAAMAIAAABlHjBjLA,aOvjyyLA;profile-level-id=640028\r\nm=audio 0 RTP/AVP 97\r\na=rtpmap:97 mpeg4-generic/16000/1\r\n": "1920 x 1080 H.264 + AAC",
		video + "H264/90000\r\na=fmtp:96 sprop-parameter-sets=Z0LAKIxoB4AiflgHhEI1\r\n":                                                                      "1920 x 1080 H.264",
		video + "H264/90000\r\na=fmtp:96 sprop-parameter-sets=Z2QAHqzZQKAv+XAWoMDA1KAAAAMAIAAABlHixbLA\r\nm=audio 0 RTP/AVP 0\r\n":                           "640 x 360 H.264 + G.711",
		video + "H264/90000\r\na=fmtp:96 sprop-parameter-sets=Z0LAHoxoCgL/lgHhEI1A\r\n":                                                                      "640 x 360 H.264",
		video + "H264/90000\r\na=fmtp:96 sprop-parameter-sets=Z2QAHqzZQLASbAUoMDA1KAAAAwAIAAADAZR4sWyw\r\n":                                                  "704 x 576 H.264",
		video + "H264/90000\r\na=fmtp:96 sprop-parameter-sets=Z2QAMqzZQCiA9flwFqAgICgAAAMACAAAAwGUeMGMsA==\r\n":                                              "2592 x 1944 H.264",
		video + "H264/90000\r\na=fmtp:96 sprop-parameter-sets=Z2QAH6zZQFAFuwFqAgICgAAAAwCAAAAeR4wYyw==\r\n":                                                  "1280 x 720 H.264",
		video + "H265/90000\r\na=fmtp:96 sprop-vps=QAE=; sprop-sps=QgEBAWAAAAMAkAAAAwAAAwB4oAPAgBDlllZpJMr/8AAQABagICAggAAAAwCAAAAMhA==; sprop-pps=RAE=\r\n": "1920 x 1080 H.265",
		video + "H265/90000\r\na=fmtp:96 sprop-sps=QgEBAWAAAAMAkAAAAwAAAwA/oAUCAWlllZpJMr/8AAQABagwMDAgAAADACAAAAMDIQ==\r\n":                                 "640 x 360 H.265",
		video + "H265/90000\r\na=fmtp:96 sprop-sps=QgEBAWAAAAMAkAAAAwAAAwCWoAFEIAeZZZWaSTK//AAEAAWoCAgIIAAAAwAgAAADAyE=\r\n":                                 "2592 x 1944 H.265",
		video + "H264/90000\r\na=framesize:96 1280-720\r\n":                                                                                                  "1280 x 720 H.264",
		"m=video 0 RTP/AVP 26\r\na=x-dimensions:800,600\r\n":                                                                                                 "800 x 600 JPEG",
		video + "MP4V-ES/90000\r\na=cliprect:0,0,480,640\r\n":                                                                                                "640 x 480 MPEG-4",
		video + "H264/90000\r\nm=video 0 RTP/AVP 98\r\na=rtpmap:98 H265/90000\r\n":                                                                           "H.264",
		video + "H264/90000\r\na=fmtp:96 sprop-parameter-sets=Z2QA,!!,Zw==\r\n":                                                                              "H.264",
		"m=audio 0 RTP/AVP 8\r\n": " + G.711",
		"m=video\r\n=\r\na=\r\n":  "",
	} {
		if got := pictureOf(sdp).text(); got != want {
			t.Errorf("%q, want %q\n%s", got, want, sdp)
		}
	}
}

func FuzzPicture(f *testing.F) {
	f.Add("m=video 0 RTP/AVP 96\r\na=fmtp:96 sprop-parameter-sets=Z2QAKKzZQHgCJ+XAWoCAgKAAAAMAIAAABlHjBjLA", []byte{0x67, 100, 0, 40, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12})
	f.Fuzz(func(t *testing.T, sdp string, unit []byte) {
		if s := pictureOf(sdp).text(); len(s) > 400 || strings.Contains(s, "-") && !strings.Contains(sdp, "-") && strings.Contains(s, " x -") {
			t.Error(s)
		}
		sps.H264(unit)
		sps.H265(unit)
	})
}
