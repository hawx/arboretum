package page

import (
	"hawx.me/code/lmth"
	. "hawx.me/code/lmth/elements"
)

func pageHead(staticHash string) lmth.Node {
	return Head(lmth.Attr{},
		Meta(lmth.Attr{"charset": "utf-8"}),
		Meta(lmth.Attr{"viewport": "width=device-width, initial-scale=1.0"}),
		Title(lmth.Attr{}, lmth.Text("Arboretum")),
		Link(lmth.Attr{"rel": "stylesheet", "href": "/public/styles.css?" + staticHash, "type": "text/css"}),
	)
}
