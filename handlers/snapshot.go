package handlers

import (
	"bytes"
	"fmt"
	jpeg "image/jpeg"
	"log"
	"net/http"
	"strconv"

	"github.com/fogleman/gg"
	"github.com/golang/freetype/truetype"
	"golang.org/x/image/font/gofont/goregular"
)

// SnapshotHandler serves GET /snapshot?placeID=...&accessControlID=...[&accountID=...].
func (h *Handler) SnapshotHandler(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	placeID := query.Get("placeID")
	accessControlID := query.Get("accessControlID")

	var (
		body []byte
		err  error
	)

	acc, err := h.resolveAccount(r, placeID, "")
	if err == nil {
		placeIDInt, _ := strconv.ParseInt(placeID, 10, 64)
		targetURL := h.apiURL(fmt.Sprintf(API_VIDEO_SNAPSHOT, placeID, accessControlID))

		var status int
		status, body, err = h.doAccountRequest(
			r.Context(),
			acc,
			http.MethodGet,
			targetURL,
			nil,
			placeIDInt,
			"",
		)
		if err == nil {
			contentType := http.DetectContentType(body)
			if status != http.StatusOK {
				err = fmt.Errorf("wrong response, code: %d, result: %s", status, string(body))
			} else if contentType != "image/jpeg" {
				err = fmt.Errorf("wrong response, code: %d, Content-Type: %s, result: %s", status, contentType, string(body))
			}
		}
	}

	w.Header().Set("Content-Type", "image/jpeg")

	if err != nil {
		width := 500
		height := 281

		dc := gg.NewContext(width, height)

		font, errParse := truetype.Parse(goregular.TTF)
		if errParse == nil {
			face := truetype.NewFace(font, &truetype.Options{Size: 16})
			dc.SetFontFace(face)
		}

		dc.SetHexColor("#000000")
		dc.DrawRectangle(0, 0, float64(width), float64(height))
		dc.Fill()
		dc.SetHexColor("#ffffff")
		dc.DrawStringWrapped(
			err.Error(),
			float64(width/2),
			float64(height/2),
			0.5,
			0,
			float64(width/2),
			1,
			gg.AlignCenter,
		)
		dc.Clip()

		b := bytes.Buffer{}
		opt := jpeg.Options{Quality: 75}
		if encErr := jpeg.Encode(&b, dc.Image(), &opt); encErr != nil {
			log.Printf("jpeg.Encode: %s", encErr)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		if _, writeErr := w.Write(b.Bytes()); writeErr != nil {
			log.Println("snapshotHandler: unable to write error image")
		}
		return
	}

	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	if _, writeErr := w.Write(body); writeErr != nil {
		log.Println("snapshotHandler: unable to write image")
	}
}
