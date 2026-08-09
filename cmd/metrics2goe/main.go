package main

import (
	"crypto/rand"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	movingaverage "github.com/cdzombak/golang-moving-average"
	"github.com/tidwall/gjson"
	"gopkg.in/yaml.v3"
)

var LOGFILENAME string = "metrics2goe.log"

// var possibleEffects []int64 = {6*230, 6*3*230, 8*}
type config struct {
	VMURL              string        `yaml:"VMURL"`
	GoEURL             string        `yaml:"GoeURL"`
	GoEAPIkey          string        `yaml:"GoeAPIkey"`
	SellPrice          float64       `yaml:"sellprice"`
	HouseSOCMin        int64         `yaml:"housesocmin"`
	HouseSOCPause      time.Duration `yaml:"housesocpause"`
	CarSOCMax          int64         `yaml:"carsocmax"`
	CarSOCPause        time.Duration `yaml:"carsocpause"`
	Interval           time.Duration `yaml:"interval"`
	Voltage            int64         `yaml:"voltage"`
	once               sync.Once
	httpClient         *http.Client
	logger             *log.Logger
	MinWaitPhaseSwitch time.Duration `yaml:"minwaitphaseswitch"`
	averagewindowsize  int64         `yaml:"averagewindowsize"`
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

type rotatingWriter struct {
	current          io.WriteCloser
	currentTimeStamp time.Time
	mutex            sync.Mutex
}

func findName(s string) string {

	return s
}

func (r *rotatingWriter) rotate() error {
	newName := fmt.Sprintf("%s.%s", LOGFILENAME, rand.Text())

	r.currentTimeStamp = time.Now()

	if r.current != nil {
		// We already have a writer

		err := r.current.Close()
		if err != nil {
			return err
		}

		yesterday := time.Now().AddDate(0, 0, -1).Format(time.DateOnly)
		err = os.Rename(LOGFILENAME, fmt.Sprintf("%s.%s", LOGFILENAME, yesterday))

		if err != nil {
			return err
		}

		f, err := os.Create(newName)
		if err != nil {
			return fmt.Errorf("couldn't create new file %s for rotation: %w", newName, err)
		}

		r.current = f

		return os.Rename(newName, LOGFILENAME)
	}

	// No writer yet

	// Check if the file exists before we do anything
	st, err := os.Stat(LOGFILENAME)

	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("error while stating %s: %w", LOGFILENAME, err)
	}

	if err == nil && st.ModTime().Format(time.DateOnly) == time.Now().Format(time.DateOnly) {
		// File exists and is newish, continue writing to it

		f, err := os.OpenFile(LOGFILENAME, os.O_APPEND|os.O_WRONLY, 0644)
		if err != nil {
			return fmt.Errorf("couldn't create new file %s for rotation: %w", newName, err)
		}

		r.current = f
		return nil
	}

	if err == nil {
		// File exist and is older, needs moving out of the way

		nameForPrevious := findName(fmt.Sprint("%s.%s", LOGFILENAME, time.Now().Format(time.DateOnly)))
		err = os.Rename(LOGFILENAME, nameForPrevious)
		if err != nil {
			return fmt.Errorf("error while renaming logfile %s -> %s: %w", LOGFILENAME, nameForPrevious, err)
		}

	}

	f, err := os.Create(newName)
	if err != nil {
		return fmt.Errorf("couldn't create new file %s for rotation: %w", newName, err)
	}

	r.current = f

	return os.Rename(newName, LOGFILENAME)

}

func (r *rotatingWriter) Write(p []byte) (n int, err error) {
	r.mutex.Lock()
	defer r.mutex.Unlock()

	if r.current != nil && time.Now().Format(time.DateOnly) == r.currentTimeStamp.Format(time.DateOnly) {
		return r.current.Write(p)

	}

	err = r.rotate()
	if err != nil {
		return 0, err
	}

	return r.current.Write(p)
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

	if c.averagewindowsize == 0 {
		c.averagewindowsize = 100
	}
	if c.MinWaitPhaseSwitch == 0 {
		c.MinWaitPhaseSwitch = 15 * time.Minute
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

func (c *config) getCurrentGoEState() (nrg, amp, lmo int64, fup bool, psm int64, err error) {

	c.once.Do(func() {
		c.httpClient = &http.Client{}
	})

	goURL := fmt.Sprintf("%sapi/status?filter=nrg,amp,lmo,fup,psm", c.GoEURL)

	req, err := http.NewRequest("GET", goURL, nil)
	req.Header.Add("Authorization", "Bearer "+c.GoEAPIkey)

	if err != nil {
		return 0, 0, 0, false, 0, fmt.Errorf("making of request failed: %v")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, 0, 0, false, 0, fmt.Errorf("executing of request failed: %v", err)
	}

	if resp.StatusCode > 299 {
		return 0, 0, 0, false, 0, fmt.Errorf("unexpected status code from setting ids: %d",
			resp.StatusCode)
	}

	jsonResponse, err := io.ReadAll(resp.Body)

	v := gjson.Get(string(jsonResponse), "nrg").Array()
	nrg = v[11].Int()

	amp = gjson.Get(string(jsonResponse), "amp").Int()
	lmo = gjson.Get(string(jsonResponse), "lmo").Int()
	fup = gjson.Get(string(jsonResponse), "fup").Bool()

	psm = gjson.Get(string(jsonResponse), "psm").Int()

	return nrg, amp, lmo, fup, psm, nil
}

func (c *config) goESet(goURL string) error {

	c.once.Do(func() {
		c.httpClient = &http.Client{}
	})

	req, err := http.NewRequest("GET", goURL, nil)
	req.Header.Add("Authorization", "Bearer "+c.GoEAPIkey)

	if err != nil {
		return fmt.Errorf("making of request failed: %v")
	}

	c.logger.Printf("Calling %s\n", goURL)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("executing of request failed: %v", err)
	}

	c.logger.Printf("Response: %d\n", resp.StatusCode)
	r, err := io.ReadAll(resp.Body)
	c.logger.Printf("\nResponse body was %s\n\n", string(r))

	if resp.StatusCode > 299 {
		return fmt.Errorf("unexpected status code from setting: %d",
			resp.StatusCode)
	}

	return nil
}

func (c *config) setEnergyAvailable(charge, pv int64) error {
	goURL := fmt.Sprintf("%sapi/set?ids=%s", c.GoEURL,
		url.QueryEscape(
			fmt.Sprintf("{\"pGrid\": %d, \"pPv\": %d, \"pAkku\": 0}", charge, pv)))

	c.logger.Printf("Setting charge: {\"pGrid\": %d, \"pPv\": %d}\n", charge, pv)

	return c.goESet(goURL)
}

func (c *config) setPhases(numPhases int64) error {

	phaseNum := 1
	if numPhases == 3 {
		phaseNum = 2
	}

	goURL := fmt.Sprintf("%sapi/set?psm=%d", c.GoEURL, phaseNum)

	c.logger.Printf("Setting phases")
	return c.goESet(goURL)
}

func (c *config) setCurrent(goodCurrent int64) error {

	goURL := fmt.Sprintf("%sapi/set?amp=%d", c.GoEURL,
		goodCurrent)

	c.logger.Printf("Setting current: %d", goodCurrent)

	return c.goESet(goURL)
}

func main() {
	c := readConfig()
	c.logger = log.New(&rotatingWriter{}, "", log.LstdFlags)
	c.logger.Printf("metrics2goe starting")

	c.logger.Printf("Config: %v", c)

	m := &metrics{}

	err := c.getMetrics(m)
	for err != nil {
		err = c.getMetrics(m)

	}

	var lastSwitchedPhase time.Time

	effectAverages := movingaverage.New(movingaverage.Options{Window: int(c.averagewindowsize)})

	go func() {
		for {
			time.Sleep(c.Interval)

			if m.housesoc < c.HouseSOCMin {
				c.logger.Printf("House SOC too low, will pause for a while (%d < %d)\n", m.housesoc, c.HouseSOCMin)
				time.Sleep(c.HouseSOCPause)

				continue
			}

			if m.carsoc > c.CarSOCMax {
				c.logger.Printf("Car SOC too high, will pause for a while (%d > %d)\n", m.carsoc, c.CarSOCMax)
				time.Sleep(c.CarSOCPause)

				continue
			}

			// also, we shouldn't charge from battery, if flow from
			// battery, we're either discharging or charging. Either way,
			// we don't want to charge the car

			if m.sellprice > c.SellPrice {
				// Don't charge if we could sell with good profit
				c.logger.Printf("Skipping because expensive, export: %d, Solar production: %d price: %g\n", m.grid, m.solar, m.sellprice)
				continue
			}

			activeCharge, amp, lmo, fup, psm, err := c.getCurrentGoEState()

			if err != nil {
				activeCharge = 0
			}

			nonChargingLoad := m.load - activeCharge
			remainingEffect := m.solar - nonChargingLoad - activeCharge
			effectAverages.Add(float64(remainingEffect + activeCharge))

			c.logger.Printf("Passing along grid export: %d, Solar production: %d, price: %g, battery: %d, activeCharge: %d, nonCharging %d, remainingEffect %d\n",
				m.grid, m.solar, m.sellprice, m.battery, activeCharge, nonChargingLoad, remainingEffect)
			err = c.setEnergyAvailable(-remainingEffect, m.solar)

			if err != nil {
				c.logger.Printf("setEnergyAvailable failed: %v\n", err)
			}

			if lmo != 4 || fup != true {
				// We always update availabel energy, but we don't want to mess
				// with amp if we're not using sun to charge
				continue
			}

			// Using solar

			phases := int64(0)
			if psm == 1 {
				phases = 1
			}
			if psm == 2 {
				// 3 phases
				phases = 3
			}

			var goodPhases int64
			if effectAverages.Avg() > float64(3*c.Voltage*6)*1.1 {
				goodPhases = 3
			} else {
				goodPhases = 1
			}

			maySwitchPhase := lastSwitchedPhase.Before(time.Now().Add(-c.MinWaitPhaseSwitch))

			if maySwitchPhase && goodPhases != phases {
				// Phase switch *possible*

				err = c.setPhases(phases)
				if err != nil {
					c.logger.Printf("setPhases failed: %v\n", err)
					continue
				}

				phases = goodPhases
				lastSwitchedPhase = time.Now()
			}

			if phases == 0 {
				c.logger.Printf("phases is 0")
				c.logger.Printf("ls: %v", lastSwitchedPhase)
				c.logger.Printf("time now: %v", time.Now())
				c.logger.Printf("switch allowed: %v",
					lastSwitchedPhase.Add(c.MinWaitPhaseSwitch))
				c.logger.Printf("psm: %v, phases: %v, goodphases: %v mayswitch: %v", psm, phases, goodPhases, maySwitchPhase)
			}

			goodCurrent := (activeCharge + remainingEffect) / phases / c.Voltage
			if amp == goodCurrent {
				// No need to change anything
				continue
			}

			if goodCurrent < 6 || goodCurrent > 16 {
				// Doesn't make sense
				continue
			}

			err = c.setCurrent(goodCurrent)
			if err != nil {
				c.logger.Printf("setEnergyAvailable failed: %v\n", err)
			}
		}
	}()

	for {
		time.Sleep(1 * time.Second)
		err := c.getMetrics(m)

		if err != nil {
			c.logger.Printf("error while getting metrics: %v\n", err)
		}
	}
}
