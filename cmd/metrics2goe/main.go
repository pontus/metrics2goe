package main

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
	"gopkg.in/yaml.v3"
)

// var possibleEffects []int64 = {6*230, 6*3*230, 8*}
type config struct {
	VMURL       string  `yaml:"VMURL"`
	GoEURL      string  `yaml:"GoeURL"`
	GoEAPIkey   string  `yaml:"GoeAPIkey"`
	SellPrice   float64 `yaml:"sellprice"`
	HouseSOCMin int64   `yaml:"housesocmin"`
	CarSOCMax   int64   `yaml:"carsocmax"`
	once        sync.Once
	httpClient  *http.Client
	// resultingEffect is the sum of the effect as has been passed so far
}

type metrics struct {
	battery   int64
	solar     int64
	load      int64
	carsoc    int64
	housesoc  int64
	grid      int64
	sellprice float64
}

func readConfig() *config {
	yamlData, err := os.ReadFile("config.yaml")
	if err != nil {
		panic("can't open/read config")
	}
	c := config{}

	err = yaml.Unmarshal(yamlData, &c)
	if err != nil {
		fmt.Printf("failed to read config: %v", err)
		panic("bye")
	}

	return &c
}

func (c *config) getMetrics(m *metrics) error {

	c.once.Do(func() {
		c.httpClient = &http.Client{}
	})

	form := url.Values{}
	form.Set("query", "(solar_production{source=\"solis\"},soc,stateofcharge,grid,load,battery,selltotal)")

	req, err := http.NewRequest("POST", c.VMURL, strings.NewReader(form.Encode()))
	req.Header.Add("Content-Type", "application/x-www-form-urlencoded")

	if err != nil {
		return fmt.Errorf("making of request failed: %v")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("executing of request failed: %v", err)
	}

	jsonResponse, err := io.ReadAll(resp.Body)

	v := gjson.Get(string(jsonResponse), "data.result").Array()

	for _, metric := range v {
		timestamp := metric.Get("value.0").Int()

		if timestamp <= time.Now().Unix()-20*60 {
			continue
		}

		name := metric.Get("metric.__name__").String()

		var intval int64
		var floatval float64

		if name == "selltotal" {
			floatval = metric.Get("value.@reverse.0").Float()

		} else {

			intval = metric.Get("value.@reverse.0").Int()
		}

		switch name {
		case "grid":
			m.grid = intval
		case "soc":
			m.housesoc = intval
		case "stateofcharge":
			m.carsoc = intval
		case "load":
			m.load = intval
		case "battery":
			m.battery = intval
		case "solar_production":
			m.solar = intval
		case "selltotal":
			m.sellprice = floatval
		}

	}

	return nil
}

func (c *config) getCurrentCharge() (int64, error) {

	c.once.Do(func() {
		c.httpClient = &http.Client{}
	})

	goURL := fmt.Sprintf("%sapi/status?filter=nrg", c.GoEURL)

	req, err := http.NewRequest("GET", goURL, nil)
	req.Header.Add("Authorization", "Bearer "+c.GoEAPIkey)

	if err != nil {
		return 0, fmt.Errorf("making of request failed: %v")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("executing of request failed: %v", err)
	}

	if resp.StatusCode > 299 {
		return 0, fmt.Errorf("unexpected status code from setting ids: %d",
			resp.StatusCode)
	}

	jsonResponse, err := io.ReadAll(resp.Body)

	v := gjson.Get(string(jsonResponse), "nrg").Array()
	x := v[11]

	return x.Int(), nil
}

func (c *config) setCharge(charge, pv int64) error {

	c.once.Do(func() {
		c.httpClient = &http.Client{}
	})

	goURL := fmt.Sprintf("%sapi/set?ids=%s", c.GoEURL,
		url.QueryEscape(
			fmt.Sprintf("{\"pGrid\": %d, \"pPv\": %d, \"pAkku\": 0}", charge, pv)))

	fmt.Printf("{\"pGrid\": %d, \"pPv\": %d}\n", charge, pv)

	req, err := http.NewRequest("GET", goURL, nil)
	req.Header.Add("Authorization", "Bearer "+c.GoEAPIkey)

	if err != nil {
		return fmt.Errorf("making of request failed: %v")
	}

	fmt.Printf("Calling %s\n", goURL)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("executing of request failed: %v", err)
	}

	fmt.Printf("Response: %d\n", resp.StatusCode)
	r, err := io.ReadAll(resp.Body)
	fmt.Printf("\nResponse body was %s\n\n", string(r))

	if resp.StatusCode > 299 {
		return fmt.Errorf("unexpected status code from setting ids: %d",
			resp.StatusCode)
	}

	return nil
}

func main() {
	c := readConfig()

	m := &metrics{}

	err := c.getMetrics(m)
	for err != nil {
		err = c.getMetrics(m)

	}

	go func() {
		var passZero int

		for {
			time.Sleep(5 * time.Second)

			if passZero > 0 {
				// After each change, wait some time so that it have time to
				// be reflected in metrics

				fmt.Printf("Doing setCharge 0 to keep current values\n")
				err = c.setCharge(0, m.solar)

				if err != nil {
					fmt.Printf("setCharge failed: %v", err)
				}
				passZero--
				continue
			}

			if m.housesoc < c.HouseSOCMin {
				fmt.Printf("Skipping because house SOC too low: (%d < %d)\n", m.housesoc, c.HouseSOCMin)
				continue
			}

			if m.carsoc > c.CarSOCMax {
				fmt.Printf("Skipping because car SOC too high: (%d > %d)\n", m.carsoc, c.CarSOCMax)
				continue
			}

			// also, we shouldn't charge from battery, if flow from
			// battery, we're either discharging or charging. Either way,
			// we don't want to charge the car

			if m.sellprice > c.SellPrice {
				// Don't charge if we could sell with good profit
				fmt.Printf("Skipping because expensive, export: %d, Solar production: %d price: %g\n", m.grid, m.solar, m.sellprice)
				continue
			}

			activeCharge, err := c.getCurrentCharge()
			if err != nil {
				activeCharge = 0
			}

			nonChargingLoad := m.load - activeCharge
			remainingEffect := m.solar - nonChargingLoad - activeCharge

			// if passCharge < -750 {
			// 	fmt.Printf("Skipping because we're interferring with battery: grid %d, Solar production: %d price: %g battery: %d\n",
			// 		m.grid, m.solar, m.sellprice, m.battery)
			// 	continue
			// }

			// After this, don't do anything for a while
			// passZero = 15

			fmt.Printf("Passing along grid export: %d, Solar production: %d, price: %g, battery: %d, activeCharge: %d, nonCharging %d, remainingEffect %d\n",
				m.grid, m.solar, m.sellprice, m.battery, activeCharge, nonChargingLoad, remainingEffect)
			err = c.setCharge(-remainingEffect, m.solar)

			if err != nil {
				fmt.Printf("setCharge failed: %v\n", err)
			}
		}
	}()

	for {
		time.Sleep(1 * time.Second)
		err := c.getMetrics(m)

		if err != nil {
			fmt.Printf("error while getting metrics: %v\n", err)
		}
	}
}
