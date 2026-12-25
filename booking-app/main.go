package main

import (
	"booking-app/helper" // Adjust the import path according to your project structure
	"fmt"
)

// Package-level variables: declared outside any function,
// so every function in this package can read and change them.
const conferenceTickets int = 50

var conferenceName = "Go Conference"
var remainingTickets uint = 50
var bookings = make([]UserData, 0) // Slice of UserData structs to store user data

type UserData struct {
	FirstName   string
	LastName    string
	Email       string
	UserTickets uint
}

func main() {
	helper.GreetUsers(conferenceName, conferenceTickets, remainingTickets)

	for remainingTickets > 0 && len(bookings) < conferenceTickets {
		firstName, lastName, email, userTickets := getUserInput()
		isValidName, isValidEmail, isValidTicketNumber := helper.ValidateUserInput(firstName, lastName, email, userTickets, remainingTickets)

		if isValidName && isValidEmail && isValidTicketNumber {
			bookTicket(firstName, lastName, email, userTickets)

			firstNames := getFirstNames()
			fmt.Printf("The first names of bookings are: %q\n", firstNames)

			if remainingTickets == 0 {
				fmt.Println("Our conference is booked out. Come back next year.")
				break
			}
		} else {
			printValidationErrors(isValidName, isValidEmail, isValidTicketNumber)
		}
	}
}

func getUserInput() (string, string, string, uint) {
	var firstName string
	var lastName string
	var email string
	var userTickets uint

	fmt.Println("Enter your first name:")
	fmt.Scan(&firstName)
	fmt.Println("Enter your last name:")
	fmt.Scan(&lastName)
	fmt.Printf("Welcome %v %v\n", firstName, lastName)
	fmt.Println("Enter your email:")
	fmt.Scan(&email)
	fmt.Println("Enter number of tickets you want to book:")
	fmt.Scan(&userTickets)

	return firstName, lastName, email, userTickets
}

func printValidationErrors(isValidName bool, isValidEmail bool, isValidTicketNumber bool) {
	if !isValidName {
		fmt.Println("First name or last name you entered is too short.")
	}
	if !isValidEmail {
		fmt.Println("Email address you entered doesn't contain '@' sign.")
	}
	if !isValidTicketNumber {
		fmt.Println("Number of tickets you entered is invalid.")
	}

}

func bookTicket(firstName string, lastName string, email string, userTickets uint) {
	fmt.Println("Your input data is valid. Proceeding with booking...")

	remainingTickets = remainingTickets - userTickets
	var userData = UserData{
		FirstName:   firstName,
		LastName:    lastName,
		Email:       email,
		UserTickets: userTickets,
	}

	fmt.Printf("User data is: %v\n", userData)
	bookings = append(bookings, userData)

	fmt.Printf("List of bookings is %v\n", bookings)

	fmt.Printf("Thank you %v %v for booking %v tickets. You will receive a confirmation email at %v\n", firstName, lastName, userTickets, email)
	fmt.Printf("%v tickets remaining for %v\n", remainingTickets, conferenceName)
}

func updateEmail(user UserData, newEmail string) {
	user.Email = newEmail
}
func updateEmailPointer(user *UserData, newEmail string) {
	user.Email = newEmail
}

func getFirstNames() []string {
	firstNames := []string{}
	for _, booking := range bookings {
		firstNames = append(firstNames, booking.FirstName)
	}
	return firstNames
}
