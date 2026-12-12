package main

import (
	"context"
	"os"
	"slices"
	"strings"

	"jellyscale/internal/testenv"
	"jellyscale/tools/fixturekit"
)

// Every title is a coined word, so that none is a real film's, and every picture and sound is generated. A task that
// teaches the server a new kind of film adds one here.

func makeCollection(ctx context.Context, root string) error {
	scratch, err := os.MkdirTemp("", "jellyscale-dev-inputs-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	m := fixturekit.NewMaker(ctx, root, scratch, 0)

	// Several versions of one film, and a cut of its own.
	m.Film("Vessimarq (2019)/Vessimarq (2019).mkv", "1920x1080")
	m.Film("Vessimarq (2019)/Vessimarq.2019.480p.mp4", "854x480")
	m.Film("Vessimarq (2019)/Vessimarq (2019) - Director's Cut.mkv", "1280x720")

	m.ManyTracks("The Polyquorum (2021).mkv")
	m.Mp4Tracks("Mubbrelin (2008).mp4")
	m.BesideFiles("Sidrelloq (2015)/Sidrelloq (2015)")
	m.DVD("Dovandrelle (1998).mkv")
	m.Surround("Ombrasquet (2021).mkv")
	m.UltraHD("Quorvandine (2022).mkv")
	m.Film("Зелмирка (2017).mkv", "640x360")

	// HDR, Dolby Vision and AV1. The first is also there in SDR.
	m.HDR("Hadrimelk (2020)/Hadrimelk (2020).mp4", testenv.HDRFilm{Base: "pq"})
	m.Film("Hadrimelk (2020)/Hadrimelk.2020.1080p.mkv", "1920x1080")
	m.HDR("Lumagreffe (2018).mp4", testenv.HDRFilm{Base: "hlg"})
	m.HDR("Dobravique (2023).mp4", testenv.HDRFilm{Base: "pq", DVProfile: 8, DVCompat: 1})
	m.HDR("Tenplavo (2022).mp4", testenv.HDRFilm{Base: "pq", HDR10Plus: true})
	av1 := slices.Concat(m.Inputs("1280x720"), []string{
		"-c:v", "libsvtav1", "-preset", "12", "-pix_fmt", "yuv420p10le", "-c:a", "libopus", "-metadata:s:a:0", "language=eng",
	})
	m.FFmpeg(append(av1, m.Path("Avtrobel (2024).mkv"))...)

	// Names that show how a list sorts and jumps to a letter.
	for _, name := range []string{"2 Brindlequins (2010)", "10 Brindlequins (2011)", "Éblorvane (2012)", "Marquevost (1987)", "Wintrelque"} {
		m.Film(name+".mkv", "640x360")
	}
	m.Film("Jorvalune (2005) - Part 1.mkv", "640x360")
	m.Film("Jorvalune (2005) - Part 2.mkv", "640x360")

	// Films that can't be used, each for its own reason.
	m.Unreadable("Discavorn (2003).iso")
	m.Unreadable("Tornavequ (2007).mkv")
	m.SoundOnly("Murmellisk (2014).mkv")
	m.Unreadable("Drovaquine (2006)/BDMV/STREAM/00000.m2ts") // A disc folder.

	for _, name := range strings.Fields("S01E01_-_First_Sample S01E02_-_Second_Sample S01E03 S02E01-E02_-_Double_Sample") {
		season := "Season " + name[1:3]
		m.Episode("Kestravolt (2016)/" + season + "/Kestravolt - " + strings.ReplaceAll(name, "_", " ") + ".mkv")
	}
	m.Episode("Kestravolt (2016)/Specials/Kestravolt - S00E01 - Special Sample.mkv")
	m.Episode("Nuvellisk (2020)/Season 1/Nuvellisk - 1x01 - First Sample.mkv")
	m.Episode("Nuvellisk (2020)/Season 1/Nuvellisk - 1x02 - Second Sample.mkv")

	// Posters, in each place one is found. The other titles have none.
	m.Poster("Vessimarq (2019)/Vessimarq (2019).jpg")
	m.Poster("Hadrimelk (2020)/poster.jpg")
	m.Poster("The Polyquorum (2021)-poster.jpg")
	m.Poster("Зелмирка (2017).jpg")
	m.Poster("Kestravolt (2016)/poster.jpg")
	return m.Err()
}
