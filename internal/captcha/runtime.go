package captcha

import _ "embed"

//go:embed runtime/captcha.cjs
var CaptchaRuntime []byte

//go:embed runtime/captcha_browser.cjs
var CaptchaBrowserRuntime []byte

//go:embed runtime/captcha_native.cjs
var CaptchaNativeRuntime []byte

//go:embed runtime/captcha_slider.cjs
var CaptchaSliderRuntime []byte

//go:embed runtime/captcha_slider.py
var CaptchaSliderOCR []byte
